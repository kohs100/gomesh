package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

var errSkip = errors.New("skipped")

type result struct {
	name, status, detail string
	took                 time.Duration
}

type report struct {
	mu      sync.Mutex
	results []result
}

func (r *report) run(name string, fn func() (string, error)) {
	fmt.Printf("--- %-28s ", name)
	start := time.Now()
	detail, err := fn()
	res := result{name: name, status: "PASS", detail: detail, took: time.Since(start).Round(100 * time.Millisecond)}
	switch {
	case errors.Is(err, errSkip):
		res.status, res.detail = "SKIP", err.Error()
	case err != nil:
		res.status = "FAIL"
		res.detail = strings.TrimSpace(detail + " " + err.Error())
	}
	fmt.Printf("%s (%v) %s\n", res.status, res.took, res.detail)
	r.mu.Lock()
	r.results = append(r.results, res)
	r.mu.Unlock()
}

type cliResult struct {
	code           int
	stdout, stderr []byte
	took           time.Duration
}

// dial runs `gomesh dial` on a local node.
func (s *suite) dial(from, alias, service string, stdin []byte) cliResult {
	cmd := s.gomesh("dial", alias, service)
	cmd.Env = append(os.Environ(), "GOMESH_CONTROL_SOCKET="+from+".sock")
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	res := cliResult{stdout: stdout.Bytes(), stderr: stderr.Bytes(), took: time.Since(start)}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.code = exit.ExitCode()
	} else if err != nil {
		res.code = -1
		res.stderr = append(res.stderr, err.Error()...)
	}
	return res
}

func random(size int) []byte {
	b := make([]byte, size)
	rand.Read(b)
	return b
}

func (s *suite) routes(ctx context.Context, alias string) (hopCounts, error) {
	st, err := s.metrics(ctx, alias)
	if err != nil {
		return hopCounts{}, err
	}
	return routeCounts(st), nil
}

func (s *suite) localRoutes(ctx context.Context) (hopCounts, error) { return s.routes(ctx, "local") }

// checkHops verifies which route kind a session used, from the change in
// the source's per-hop session counters. Relay walk probes and background
// punch signaling are not sessions and do not count.
func checkHops(before, after hopCounts, want int) error {
	var delta hopCounts
	ok := true
	for i := range delta {
		delta[i] = after[i] - before[i]
		if (i == want) != (delta[i] == 1) {
			ok = false
		}
	}
	if !ok {
		return fmt.Errorf("route counters changed by %v, want one %d-hop session", delta[:], want)
	}
	return nil
}

func (s *suite) testConfigValidation() (string, error) {
	bad := strings.Replace(s.config(s.n("local")), "{name: tcp, proto: tcp, ", "{name: tcp, ", 1)
	path := filepath.Join(s.out, "bad.yaml")
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.bin["gomesh-amd64"], "serve", "bad.yaml")
	cmd.Dir = s.out
	out, err := cmd.CombinedOutput()
	if err == nil || ctx.Err() != nil {
		return "", fmt.Errorf("serve accepted a rule with ports but no proto")
	}
	if !strings.Contains(string(out), "lists ports but no proto") {
		return "", fmt.Errorf("unexpected error: %s", out)
	}
	return strings.TrimSpace(string(out)), nil
}

func (s *suite) testStatusAll() (string, error) {
	cmd := s.gomesh("status", "--all")
	cmd.Env = append(os.Environ(), "GOMESH_CONTROL_SOCKET=local.sock")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	var result struct {
		Nodes    map[string]json.RawMessage `json:"nodes"`
		Failures map[string]string          `json:"failures"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return "", err
	}
	var want, got []string
	for _, n := range s.nodes {
		if n.run {
			want = append(want, n.alias)
		}
	}
	for alias := range result.Nodes {
		got = append(got, alias)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		return "", fmt.Errorf("nodes %v, want %v (failures %v)", got, want, result.Failures)
	}
	var down []string
	for _, n := range s.nodes {
		if !n.run {
			down = append(down, n.alias)
		}
	}
	slices.Sort(down)
	if failed := slices.Sorted(maps.Keys(result.Failures)); !slices.Equal(failed, down) {
		return "", fmt.Errorf("failures %v, want %v (not running)", result.Failures, down)
	}
	if bytes.Contains(out, []byte(`"alias"`)) {
		return "", fmt.Errorf("status still reports an alias field")
	}
	return fmt.Sprintf("%d nodes, ghost: %s", len(got), result.Failures["ghost"]), nil
}

// pathTargets are first sessions: before any of them, no node has a
// session to its target, so a forwarded one shows the walk's shortest path.
var pathTargets = []struct {
	from, alias string
	hops        int
	why         string
}{
	{"local", "relay-a", 0, "direct TCP to an outside relay"},
	{"local", "relay-b", 0, "direct TCP to an outside relay"},
	{"local", "lab", 0, "inside↔inside via DCUtR"},
	{"local", "relay-far", 1, "relay unreachable from inside; relay-b reports it"},
	{"local", "nat", 2, "no shared relay: relay-b → relay-far"},
	{"edge", "relay-far", 2, "relay target, relay-a ✕ relay-far"},
	{"edge", "nat", 3, "relay-a → relay-b → relay-far"},
}

// testFwdPunch waits for local's background hole punch to nat (signaled
// through the forwarding path, since they share no relay for DCUtR), then
// checks that a new session goes direct.
func (s *suite) testFwdPunch(ctx context.Context) (string, error) {
	start := time.Now()
	for {
		st, err := s.status(ctx, "local")
		if err != nil {
			return "", err
		}
		if connected(st, s.n("nat").peerID) {
			m, err := s.metrics(ctx, "local")
			if err != nil {
				return "", err
			}
			ok, _ := m["fwd_punch_success"].(float64)
			detail, err := s.testDialPath(ctx, "local", "nat", 0)
			return fmt.Sprintf("direct %v after the first session (fwd_punch_success %v); then %s", time.Since(start).Round(time.Second), ok, detail), err
		}
		if time.Since(start) > 60*time.Second {
			m, _ := s.metrics(ctx, "local")
			return "", fmt.Errorf("no direct local↔nat connection after 60s (fwd_punch_failure %v)", m["fwd_punch_failure"])
		}
		time.Sleep(time.Second)
	}
}

func (s *suite) testDialPath(ctx context.Context, from, alias string, hops int) (string, error) {
	before, err := s.routes(ctx, from)
	if err != nil {
		return "", err
	}
	payload := random(1 << 20)
	res := s.dial(from, alias, "echo", payload)
	if res.code != 0 {
		return "", fmt.Errorf("exit %d: %s", res.code, res.stderr)
	}
	if !bytes.Equal(res.stdout, payload) {
		return "", fmt.Errorf("echo mismatch (%d of %d bytes)", len(res.stdout), len(payload))
	}
	after, err := s.routes(ctx, from)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("1 MiB echo in %v", res.took.Round(time.Millisecond)), checkHops(before, after, hops)
}

func (s *suite) testBulk(alias string) (string, error) {
	payload := random(16 << 20)
	res := s.dial("local", alias, "echo", payload)
	if res.code != 0 || !bytes.Equal(res.stdout, payload) {
		return "", fmt.Errorf("exit %d, %d bytes back: %s", res.code, len(res.stdout), res.stderr)
	}
	mbps := float64(len(payload)*8) / res.took.Seconds() / 1e6
	return fmt.Sprintf("16 MiB each way in %v (≈%.0f Mbps per direction)", res.took.Round(time.Millisecond), mbps), nil
}

func (s *suite) testSocksConnect() (string, error) {
	auth := socksOptions{user: socksUser, pass: socksPass}
	var lines []string
	for _, host := range []string{"lab.mesh", s.n("relay-far").ipv6, "nat.mesh"} {
		conn, err := socksConnect(socksAuth, host, portTCPEcho, auth)
		if err != nil {
			return strings.Join(lines, "; "), fmt.Errorf("%s: %w", host, err)
		}
		took, err := echoCheck(conn, 256<<10)
		conn.Close()
		if err != nil {
			return strings.Join(lines, "; "), fmt.Errorf("%s: %w", host, err)
		}
		lines = append(lines, fmt.Sprintf("%s %v", host, took.Round(time.Millisecond)))
	}
	return strings.Join(lines, "; "), nil
}

// testExit sends CONNECTs through nat's exit service. The exit dials from
// nat's own network, so "localhost" is nat's echo helper (no inbound port
// rule applies), and names are resolved on nat.
func (s *suite) testExit() (string, error) {
	conn, err := socksConnect(exitViaNat, "localhost", portTCPEcho, socksOptions{})
	if err != nil {
		return "", fmt.Errorf("localhost via nat: %w", err)
	}
	took, err := echoCheck(conn, 256<<10)
	conn.Close()
	if err != nil {
		return "", err
	}
	_, err = socksConnect(exitViaNat, "absent.invalid", 80, socksOptions{})
	if err != socksError(4) {
		return "", fmt.Errorf("unresolvable name: %v, want SOCKS reply 4", err)
	}
	_, err = socksConnect(exitViaNat, "127.0.0.1", portDenied, socksOptions{})
	if err != socksError(5) {
		return "", fmt.Errorf("closed port: %v, want SOCKS reply 5", err)
	}
	return fmt.Sprintf("nat's localhost echo 256 KiB in %v; absent.invalid → 4, closed port → 5", took.Round(time.Millisecond)), nil
}

func (s *suite) testTCPListener() (string, error) {
	conn, err := net.DialTimeout("tcp", tcpToLab, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	took, err := echoCheck(conn.(*net.TCPConn), 256<<10)
	return fmt.Sprintf("256 KiB echo via listener → lab in %v", took.Round(time.Millisecond)), err
}

func (s *suite) testDNS() (string, error) {
	cases := []struct {
		name  string
		kind  dnsmessage.Type
		rcode dnsmessage.RCode
		want  string
	}{
		{"lab.mesh.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, s.n("lab").ipv6},
		{"NAT.Mesh.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, s.n("nat").ipv6},
		{"ghost.mesh.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, s.n("ghost").ipv6},
		{"lab.mesh.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, ""},
		{"missing.mesh.", dnsmessage.TypeAAAA, dnsmessage.RCodeNameError, ""},
		{"example.org.", dnsmessage.TypeAAAA, dnsmessage.RCodeRefused, ""},
	}
	for _, c := range cases {
		m, err := dnsQuery(dnsAddr, c.name, c.kind)
		if err != nil {
			return "", fmt.Errorf("%s: %w", c.name, err)
		}
		var got string
		if len(m.Answers) == 1 {
			if aaaa, ok := m.Answers[0].Body.(*dnsmessage.AAAAResource); ok {
				got = net.IP(aaaa.AAAA[:]).String()
			}
		}
		if m.RCode != c.rcode || got != c.want || (c.want == "" && len(m.Answers) != 0) {
			return "", fmt.Errorf("%s %v: rcode %v answer %q, want %v %q", c.name, c.kind, m.RCode, got, c.rcode, c.want)
		}
	}
	return fmt.Sprintf("%d queries", len(cases)), nil
}

func (s *suite) testSocksUDP() (string, error) {
	a, err := socksAssociate(socksAuth, socksOptions{user: socksUser, pass: socksPass})
	if err != nil {
		return "", err
	}
	defer a.Close()
	var lines []string
	for _, alias := range []string{"lab", "relay-far", "nat"} {
		start := time.Now()
		from, err := a.udpEcho(alias+".mesh", portUDPEcho, 20*time.Second)
		if err != nil {
			return strings.Join(lines, "; "), err
		}
		if from.Addr().String() != s.n(alias).ipv6 || from.Port() != portUDPEcho {
			return "", fmt.Errorf("%s replied from %v", alias, from)
		}
		lines = append(lines, fmt.Sprintf("%s %v", alias, time.Since(start).Round(time.Millisecond)))
	}
	return "one association, " + strings.Join(lines, "; "), nil
}

func (s *suite) testUDPIPv6Loopback() (string, error) {
	a, err := socksAssociate(socksAuth, socksOptions{user: socksUser, pass: socksPass})
	if err != nil {
		return "", err
	}
	defer a.Close()
	from, err := a.udpEcho("lab.mesh", portUDP6, 15*time.Second)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("echo from a [::1]-only backend, reply source %v", from), nil
}

func (s *suite) testDirectOnly() (string, error) {
	conn, err := socksConnect(socksDirect, "lab.mesh", portTCPEcho, socksOptions{})
	if err != nil {
		return "", fmt.Errorf("lab (direct): %w", err)
	}
	_, err = echoCheck(conn, 64<<10)
	conn.Close()
	if err != nil {
		return "", err
	}
	_, err = socksConnect(socksDirect, "relay-far.mesh", portTCPEcho, socksOptions{})
	if code, ok := err.(socksError); !ok || code != 4 {
		return "", fmt.Errorf("relay-far without allow_fwd: got %v, want SOCKS reply 4", err)
	}
	return "lab OK; relay-far → reply 4 (host unreachable)", nil
}

func (s *suite) testACLAndExitCodes() (string, error) {
	_, err := socksConnect(socksAuth, "lab.mesh", portDenied, socksOptions{user: socksUser, pass: socksPass})
	if code, ok := err.(socksError); !ok || code != 2 {
		return "", fmt.Errorf("denied port: got %v, want SOCKS reply 2", err)
	}
	checks := []struct {
		alias, service string
		code           int
		text           string
	}{
		{"lab", "secret", 3, "DENIED"},
		{"lab", "absent", 4, "NO_SUCH_SERVICE"},
		{"ghost", "echo", 2, "PATH_FAILED"},
		{"relay-far", "secret", 3, "DENIED"}, // DENIED must survive a forwarded path
	}
	var lines []string
	for _, c := range checks {
		res := s.dial("local", c.alias, c.service, nil)
		lines = append(lines, fmt.Sprintf("%s/%s→%d", c.alias, c.service, res.code))
		if res.code != c.code || !bytes.Contains(res.stderr, []byte(c.text)) {
			return strings.Join(lines, " "), fmt.Errorf("%s %s: exit %d %q, want %d %s", c.alias, c.service, res.code, bytes.TrimSpace(res.stderr), c.code, c.text)
		}
	}
	return "port deny → reply 2; " + strings.Join(lines, " "), nil
}

func (s *suite) testAuthFlood() (string, error) {
	const sources = 4096
	var rejected, other atomic.Int64
	var wg sync.WaitGroup
	sem := make(chan struct{}, 64)
	start := time.Now()
	for i := range sources {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			ip := net.IPv4(127, 10, byte(i>>8), byte(i))
			_, err := socksHandshake(socksAuth, socksOptions{user: socksUser, pass: "wrong", source: ip, timeout: 5 * time.Second})
			if errors.Is(err, socksAuthError{}) {
				rejected.Add(1)
			} else {
				other.Add(1)
			}
		})
	}
	wg.Wait()
	detail := fmt.Sprintf("%d bad logins from distinct IPs in %v", rejected.Load(), time.Since(start).Round(time.Millisecond))
	if rejected.Load() != sources {
		return detail, fmt.Errorf("%d attempts did not get an auth rejection", other.Load())
	}
	conn, err := socksConnect(socksAuth, "lab.mesh", portTCPEcho, socksOptions{user: socksUser, pass: socksPass, source: net.IPv4(127, 20, 0, 1)})
	if err != nil {
		return detail, fmt.Errorf("valid login from a new IP while the table is full: %w", err)
	}
	_, err = echoCheck(conn, 4096)
	conn.Close()
	if err != nil {
		return detail, err
	}
	_, err = socksHandshake(socksAuth, socksOptions{user: socksUser, pass: "wrong", source: net.IPv4(127, 20, 0, 2)})
	if !errors.Is(err, socksAuthError{}) {
		return detail, fmt.Errorf("bad login from a new IP: %v", err)
	}
	return detail + "; valid login from a new IP still works", nil
}

func (s *suite) testAcceptEMFILE() (string, error) {
	edge := s.local["edge"]
	var conns []net.Conn
	var dialErrors int
	for range 400 {
		c, err := net.DialTimeout("tcp", socksEdge, time.Second)
		if err != nil {
			dialErrors++
			continue
		}
		conns = append(conns, c)
	}
	time.Sleep(3 * time.Second)
	for _, c := range conns {
		c.Close()
	}
	time.Sleep(2 * time.Second)
	if err := edge.Process.Signal(syscall.Signal(0)); err != nil {
		return "", fmt.Errorf("edge daemon died: %w", err)
	}
	log, _ := os.ReadFile(filepath.Join(s.out, "edge.log"))
	hits := strings.Count(string(log), "too many open files")
	detail := fmt.Sprintf("%d flood connections, %d EMFILE log lines", len(conns), hits)
	if hits == 0 {
		return detail, fmt.Errorf("flood never reached EMFILE, test inconclusive")
	}
	var err error
	for range 15 {
		var conn *net.TCPConn
		conn, err = socksConnect(socksEdge, "lab.mesh", portTCPEcho, socksOptions{})
		if err == nil {
			_, err = echoCheck(conn, 64<<10)
			conn.Close()
			if err == nil {
				return detail + "; daemon alive and serving afterwards", nil
			}
		}
		time.Sleep(time.Second)
	}
	return detail, fmt.Errorf("edge did not recover: %w", err)
}

func (s *suite) testStaleDirectFallback(ctx context.Context) (string, error) {
	st, err := s.status(ctx, "local")
	if err != nil {
		return "", err
	}
	if !connected(st, s.n("lab").peerID) {
		return "", fmt.Errorf("%w: no direct local↔lab connection to make stale", errSkip)
	}
	// Silently drop local↔lab packets on the lab host (lab's fixed port)
	// so the existing direct connection is half-dead but still looks open.
	rules := fmt.Sprintf(`nft add table inet gomesh_e2e &&
nft add chain inet gomesh_e2e in '{ type filter hook input priority -10; }' &&
nft add chain inet gomesh_e2e out '{ type filter hook output priority -10; }' &&
nft add rule inet gomesh_e2e in ip saddr %s th dport %d drop &&
nft add rule inet gomesh_e2e out ip daddr %s th sport %d drop`, s.conf.LocalIP, labPort, s.conf.LocalIP, labPort)
	if _, err := s.sh(ctx, s.conf.Lab.SSH, rules, nil); err != nil {
		return "", err
	}
	defer s.sh(context.Background(), s.conf.Lab.SSH, "nft delete table inet gomesh_e2e", nil)
	before, err := s.localRoutes(ctx)
	if err != nil {
		return "", err
	}
	payload := random(64 << 10)
	res := s.dial("local", "lab", "echo", payload)
	if res.code != 0 || !bytes.Equal(res.stdout, payload) {
		return "", fmt.Errorf("exit %d: %s", res.code, res.stderr)
	}
	after, err := s.localRoutes(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("session fell back to a relay in %v", res.took.Round(time.Millisecond)), checkHops(before, after, 1)
}

// udpPush keeps a SOCKS UDP association that only receives: the client
// sends one datagram and the backend pushes one per second afterwards.
type udpPush struct {
	assoc    *udpAssociation
	start    time.Time
	last     atomic.Int64 // seconds since start of the last datagram received
	received atomic.Int64
	done     chan error
}

func (s *suite) startUDPPush() (*udpPush, error) {
	a, err := socksAssociate(socksAuth, socksOptions{user: socksUser, pass: socksPass})
	if err != nil {
		return nil, err
	}
	p := &udpPush{assoc: a, start: time.Now(), done: make(chan error, 1)}
	if err := a.send("relay-far.mesh", portUDPPush, []byte("start")); err != nil {
		a.Close()
		return nil, err
	}
	if _, _, err := a.recv(20 * time.Second); err != nil {
		a.Close()
		return nil, fmt.Errorf("first pushed datagram: %w", err)
	}
	p.received.Add(1)
	go func() {
		for time.Since(p.start) < pushDuration {
			_, _, err := a.recv(10 * time.Second)
			if err != nil {
				p.done <- err
				return
			}
			p.received.Add(1)
			p.last.Store(int64(time.Since(p.start).Seconds()))
		}
		p.done <- nil
	}()
	return p, nil
}

func (p *udpPush) finish() (string, error) {
	err := <-p.done
	p.assoc.Close()
	detail := fmt.Sprintf("%d datagrams, last at %ds (idle limit 120s)", p.received.Load(), p.last.Load())
	if p.last.Load() < 140 {
		return detail, fmt.Errorf("receive-only UDP session ended early: %v", err)
	}
	return detail, nil
}

func (s *suite) signalAll(ctx context.Context) error {
	for _, cmd := range s.local {
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			return err
		}
	}
	for _, n := range s.nodes {
		if n.run && n.host != "" {
			if _, err := s.sh(ctx, n.host, "kill -HUP $(cat "+n.alias+".pid)", nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *suite) testRevoke(ctx context.Context) (string, error) {
	cmd := s.gomesh("dial", "lab", "echo")
	cmd.Env = append(os.Environ(), "GOMESH_CONTROL_SOCKET=edge.sock")
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}
	defer cmd.Process.Kill()
	stdin.Write([]byte("ping"))
	var echo [4]byte
	got := make(chan error, 1)
	go func() { _, err := io.ReadFull(stdout, echo[:]); got <- err }()
	select {
	case err := <-got:
		if err != nil || string(echo[:]) != "ping" {
			return "", fmt.Errorf("session did not start: %v %s", err, stderr.String())
		}
	case <-time.After(20 * time.Second):
		return "", fmt.Errorf("session did not start: %s", stderr.String())
	}
	registry := s.registry(2, "edge")
	if err := os.WriteFile(filepath.Join(s.out, "registry.yaml"), []byte(registry), 0600); err != nil {
		return "", err
	}
	for _, host := range s.hosts {
		if err := s.upload(ctx, host, "registry.yaml", []byte(registry), "600"); err != nil {
			return "", err
		}
	}
	revoked := time.Now()
	if err := s.signalAll(ctx); err != nil {
		return "", err
	}
	exited := make(chan error, 1)
	go func() { io.Copy(io.Discard, stdout); exited <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-exited:
	case <-time.After(20 * time.Second):
		return "", fmt.Errorf("session from the revoked node survived the reload")
	}
	if waitErr == nil {
		return "", fmt.Errorf("session ended cleanly instead of being reset")
	}
	took := time.Since(revoked).Round(time.Millisecond)
	res := s.dial("edge", "lab", "echo", []byte("x"))
	if res.code == 0 {
		return "", fmt.Errorf("revoked node could still open a session")
	}
	return fmt.Sprintf("open session reset %v after SIGHUP (%v); new session exit %d", took, waitErr, res.code), nil
}
