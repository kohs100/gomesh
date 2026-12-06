package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The TUN path: an unmodified client inside a pasta network namespace
// reaches overlay addresses through tun0, and tun2socks turns that traffic
// into SOCKS5 sessions on the local node.
//
//	[pasta namespace]  client → tun0 (fd00:e2e::/64 only) → tun2socks ─┐
//	[host]             127.0.0.1:41080 (local's SOCKS) ←───────────────┘
//
// pasta forwards the namespace's loopback ports to ports bound on the host
// (rescanned every second), which also carries tun2socks's UDP datagrams to
// the SOCKS UDP relay port.

type tunTarget struct {
	Alias string `json:"alias"`
	IPv6  string `json:"ipv6"`
}

type tunResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

const tunSource = "fd00:e2e:ffff::1"

// tunClient runs inside the namespace and prints one JSON result per line.
func tunClient(args []string) error {
	flags := flag.NewFlagSet("tun-client", flag.ExitOnError)
	tun2socks := flags.String("tun2socks", "", "tun2socks binary")
	targetsJSON := flags.String("targets", "", "JSON list of targets")
	flags.Parse(args)
	var targets []tunTarget
	if err := json.Unmarshal([]byte(*targetsJSON), &targets); err != nil {
		return err
	}
	proxy := fmt.Sprintf("socks5://%s:%s@%s", socksUser, socksPass, socksAuth)
	t2s := exec.Command(*tun2socks, "--device", "tun://tun0", "--proxy", proxy, "--loglevel", "warn")
	t2s.Stdout, t2s.Stderr = os.Stderr, os.Stderr
	if err := t2s.Start(); err != nil {
		return err
	}
	defer t2s.Process.Kill()
	var err error
	for range 50 {
		if err = exec.Command("ip", "link", "show", "tun0").Run(); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("tun2socks did not create tun0")
	}
	for _, cmd := range [][]string{
		{"ip", "link", "set", "tun0", "up"},
		{"ip", "-6", "addr", "add", tunSource + "/128", "dev", "tun0", "nodad"},
		{"ip", "-6", "route", "add", "fd00:e2e::/64", "dev", "tun0", "src", tunSource},
	} {
		if out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %v %s", cmd, err, out)
		}
	}
	emit := func(name string, detail string, err error) {
		r := tunResult{Name: name, OK: err == nil, Detail: detail}
		if err != nil {
			r.Detail = strings.TrimSpace(detail + " " + err.Error())
		}
		line, _ := json.Marshal(r)
		fmt.Println(string(line))
	}
	for _, t := range targets {
		addr := net.JoinHostPort(t.IPv6, fmt.Sprint(portTCPEcho))
		detail, err := tunTCPEcho(addr, 1<<20)
		emit("tun/tcp/"+t.Alias, detail, err)
	}
	for _, t := range targets {
		detail, err := tunUDPEcho(net.JoinHostPort(t.IPv6, fmt.Sprint(portUDPEcho)))
		emit("tun/udp/"+t.Alias, detail, err)
	}
	// Name resolution through the mesh DNS listener, then a plain connect.
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", dnsAddr)
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	ips, err := resolver.LookupIP(ctx, "ip6", "lab.mesh")
	cancel()
	if err == nil && len(ips) == 1 {
		detail, err := tunTCPEcho(net.JoinHostPort(ips[0].String(), fmt.Sprint(portTCPEcho)), 64<<10)
		emit("tun/dns-then-connect", "lab.mesh → "+ips[0].String()+"; "+detail, err)
	} else {
		emit("tun/dns-then-connect", fmt.Sprintf("lookup gave %v", ips), fmt.Errorf("lookup: %v", err))
	}
	// A port outside lab's inbound ACL must not carry data.
	if len(targets) > 0 {
		addr := net.JoinHostPort(targets[0].IPv6, fmt.Sprint(portDenied))
		_, err := tunTCPEcho(addr, 1024)
		if err == nil {
			emit("tun/acl-deny", addr, fmt.Errorf("denied port echoed data"))
		} else {
			emit("tun/acl-deny", "connection to a denied port failed: "+err.Error(), nil)
		}
	}
	return nil
}

func tunTCPEcho(addr string, size int) (string, error) {
	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, 20*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	took, err := echoCheck(conn.(*net.TCPConn), size)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d KiB echo in %v (connect+echo %v)", size>>10, took.Round(time.Millisecond), time.Since(start).Round(time.Millisecond)), nil
}

// tunUDPEcho uses a connected socket, so a reply only counts if it comes
// back from the overlay address and port it was sent to.
func tunUDPEcho(addr string) (string, error) {
	raddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return "", err
	}
	conn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	payload := make([]byte, 512)
	rand.Read(payload)
	buf := make([]byte, 2048)
	start := time.Now()
	for attempt := 1; time.Since(start) < 25*time.Second; attempt++ {
		if _, err := conn.Write(payload); err != nil {
			return "", err
		}
		conn.SetReadDeadline(time.Now().Add(time.Second))
		n, err := conn.Read(buf)
		if err == nil && bytes.Equal(buf[:n], payload) {
			return fmt.Sprintf("echo after %v (%d sends)", time.Since(start).Round(time.Millisecond), attempt), nil
		}
	}
	return "", fmt.Errorf("no UDP echo from %s", addr)
}

// testTUN runs tunClient in a pasta namespace and returns its results.
func (s *suite) testTUN(aliases []string) ([]tunResult, error) {
	var targets []tunTarget
	for _, alias := range aliases {
		targets = append(targets, tunTarget{alias, s.n(alias).ipv6})
	}
	spec, _ := json.Marshal(targets)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pasta", "--config-net", "--quiet", "--",
		s.bin["gmtest-amd64"], "tun-client", "-tun2socks", s.bin["tun2socks"], "-targets", string(spec))
	cmd.Dir = s.out
	logFile, err := os.Create(filepath.Join(s.out, "tun2socks.log"))
	if err != nil {
		return nil, err
	}
	defer logFile.Close()
	cmd.Stderr = logFile
	out, err := cmd.Output()
	var results []tunResult
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		var r tunResult
		if json.Unmarshal([]byte(line), &r) == nil && r.Name != "" {
			results = append(results, r)
		}
	}
	if err != nil {
		log, _ := os.ReadFile(logFile.Name())
		return results, fmt.Errorf("tun client: %v: %s", err, bytes.TrimSpace(tail(log, 600)))
	}
	return results, nil
}

func tail(b []byte, n int) []byte {
	if len(b) > n {
		return b[len(b)-n:]
	}
	return b
}

// buildTun2socks installs tun2socks into the work directory without making
// it a dependency of this module.
func (s *suite) buildTun2socks(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "go", "install", "github.com/xjasonlyu/tun2socks/v2@"+tun2socksVersion)
	cmd.Env = append(os.Environ(), "GOBIN="+filepath.Join(s.out, "bin"), "GOFLAGS=", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build tun2socks: %v\n%s", err, out)
	}
	s.bin["tun2socks"] = filepath.Join(s.out, "bin", "tun2socks")
	return nil
}

const tun2socksVersion = "v2.7.0"
