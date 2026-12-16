// Command gmtest is gomesh's end-to-end suite on real hosts.
//
//	go run ./e2e/gmtest run [-hosts e2e/hosts.json] [-out DIR] [-keep]
//	go run ./e2e/gmtest stop    # stop a mesh left running by -keep
//
// It builds gomesh for each host, installs it under ~/gomesh-e2e on the
// ssh hosts named in the hosts file, starts every daemon plus loopback test backends,
// runs the checks from this host, then stops everything and collects logs.
// The same binary provides those backends: gmtest helper <kind> <addr>.
//
// Traffic leaving inside_cidr stays on TCP (registry rule
// udpwall-boundary); the only UDP sent is small test datagrams carried
// inside mesh streams.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "tun-client" {
		if err := tunClient(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "helper" {
		if err := helper(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) < 2 || (os.Args[1] != "run" && os.Args[1] != "stop") {
		fmt.Fprintln(os.Stderr, "usage: gmtest run|stop [-hosts FILE] [-out DIR] [-keep] | gmtest helper <kind> <addr>")
		os.Exit(2)
	}
	flags := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	hostsPath := flags.String("hosts", "e2e/hosts.json", "host and address configuration")
	out := flags.String("out", "e2e/out", "local work directory (wiped first)")
	keep := flags.Bool("keep", false, "leave the mesh running after the tests")
	flags.Parse(os.Args[2:])
	abs, err := filepath.Abs(*out)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	hosts, err := loadHosts(*hostsPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if os.Args[1] == "stop" {
		// Stop a mesh left running by `run -keep`, and collect its logs.
		newSuite(hosts, abs).teardown()
		return
	}
	os.Exit(run(hosts, abs, *keep))
}

func newSuite(hosts hostsFile, out string) *suite {
	s := &suite{conf: hosts, out: out, nodes: topology(hosts), byName: map[string]*node{}, local: map[string]*exec.Cmd{}, report: &report{}}
	for _, n := range s.nodes {
		s.byName[n.alias] = n
		if n.run && n.host != "" && !contains(s.hosts, n.host) {
			s.hosts = append(s.hosts, n.host)
		}
	}
	return s
}

func run(hosts hostsFile, out string, keep bool) int {
	s := newSuite(hosts, out)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	step := func(name string, fn func() error) bool {
		fmt.Printf("=== %s\n", name)
		start := time.Now()
		if err := fn(); err != nil {
			fmt.Printf("setup failed: %v\n", err)
			return false
		}
		fmt.Printf("    done in %v\n", time.Since(start).Round(100*time.Millisecond))
		return true
	}
	defer func() {
		if !keep {
			fmt.Println("=== teardown (logs in " + filepath.Join(out, "logs") + ")")
			s.teardown()
		}
	}()
	if !step("build and install on "+strings.Join(s.hosts, ", "), func() error { return s.prepare(ctx) }) ||
		!step("start test backends", func() error { return s.startHelpers(ctx) }) ||
		!step("start daemons", func() error { return s.startDaemons(ctx) }) ||
		!step("wait for relay connections and reservations", func() error { return s.waitReady(ctx) }) {
		return 1
	}

	r := s.report
	fmt.Println("=== tests")
	r.run("config-validation", s.testConfigValidation)
	// First sessions to each target come before anything else touches them.
	for _, t := range pathTargets {
		r.run("dial-path/"+t.from+"→"+t.alias, func() (string, error) {
			detail, err := s.testDialPath(ctx, t.from, t.alias, t.hops)
			return fmt.Sprintf("%s [%d relays, %s]", detail, t.hops, t.why), err
		})
	}
	var push *udpPush
	r.run("udp-push-start", func() (string, error) {
		var err error
		push, err = s.startUDPPush()
		return "receive-only association to relay-far (fwd), finishes after ~160s", err
	})
	r.run("fwd-punch/nat", func() (string, error) { return s.testFwdPunch(ctx) })
	r.run("status-all", s.testStatusAll)
	r.run("bulk/lab", func() (string, error) { return s.testBulk("lab") })
	r.run("bulk/nat", func() (string, error) { return s.testBulk("nat") })
	r.run("socks-connect", s.testSocksConnect)
	r.run("tcp-listener", s.testTCPListener)
	r.run("exit/nat", s.testExit)
	r.run("dns", s.testDNS)
	r.run("socks-udp", s.testSocksUDP)
	r.run("udp-ipv6-loopback", s.testUDPIPv6Loopback)
	if _, err := exec.LookPath("pasta"); err != nil {
		r.run("tun", func() (string, error) { return "", fmt.Errorf("%w: pasta not installed", errSkip) })
	} else {
		results, err := s.testTUN([]string{"lab", "relay-far", "nat"})
		for _, res := range results {
			r.run(res.Name, func() (string, error) {
				if !res.OK {
					return "", errors.New(res.Detail)
				}
				return res.Detail, nil
			})
		}
		if err != nil {
			r.run("tun/client", func() (string, error) { return "", err })
		}
	}
	r.run("direct-only-policy", s.testDirectOnly)
	r.run("acl-and-exit-codes", s.testACLAndExitCodes)
	r.run("socks-auth-flood", s.testAuthFlood)
	r.run("accept-emfile", s.testAcceptEMFILE)
	r.run("stale-direct-fallback", func() (string, error) { return s.testStaleDirectFallback(ctx) })
	if push != nil {
		r.run("udp-receive-only-idle", push.finish)
	}
	r.run("revoke", func() (string, error) { return s.testRevoke(ctx) })

	failed := 0
	var summary strings.Builder
	for _, res := range r.results {
		fmt.Fprintf(&summary, "%-4s %-28s %8v  %s\n", res.status, res.name, res.took, res.detail)
		if res.status == "FAIL" {
			failed++
		}
	}
	fmt.Printf("=== summary: %d tests, %d failed\n%s", len(r.results), failed, summary.String())
	os.WriteFile(filepath.Join(out, "report.txt"), []byte(summary.String()), 0644)
	if failed > 0 {
		return 1
	}
	return 0
}
