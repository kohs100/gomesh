package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Topology. Hosts and addresses come from hosts.json (see hosts.example.json):
//
//	local               (this host, inside a network whose boundary penalizes UDP)
//	edge                (this host; underlay allows only relay-a and the inside)
//	lab                 (lab host, inside; reachable from local by DCUtR)
//	relay-a, relay-b    (outside relays, reachable from inside over TCP)
//	relay-far           (outside relay, unreachable from inside; refuses relay-a)
//	nat                 (behind NAT; refuses relay-a and relay-b)
//	ghost               (registered, never started → path failure)
//	tun                 (this host, in a pasta network namespace during the
//	                     TUN test only: the daemon's own tun listener)
//
// The relay mesh is partial on purpose (relay-a ✕ relay-far), so paths come
// from the relay walk:
//
//	local → relay-far   [relay-b]                     1 relay
//	local → nat         [relay-b relay-far]           2 relays, then direct by fwd punch
//	edge  → relay-far   [relay-a relay-b]             2 relays (a relay target)
//	edge  → nat         [relay-a relay-b relay-far]   3 relays (edge can't punch out)

type hostSpec struct {
	SSH  string `json:"ssh"`
	IP   string `json:"ip"`
	Arch string `json:"arch"`
}

type hostsFile struct {
	LocalIP    string   `json:"local_ip"`    // this host's address as the lab host sees it
	InsideCIDR string   `json:"inside_cidr"` // the network local and lab share
	Lab        hostSpec `json:"lab"`
	RelayA     hostSpec `json:"relay_a"`
	RelayB     hostSpec `json:"relay_b"`
	RelayFar   hostSpec `json:"relay_far"`
	NAT        hostSpec `json:"nat"`
}

func loadHosts(path string) (hostsFile, error) {
	var h hostsFile
	data, err := os.ReadFile(path)
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return h, fmt.Errorf("%s: %w", path, err)
	}
	for name, spec := range map[string]hostSpec{"lab": h.Lab, "relay_a": h.RelayA, "relay_b": h.RelayB, "relay_far": h.RelayFar, "nat": h.NAT} {
		if spec.SSH == "" || spec.Arch == "" || (name != "nat" && spec.IP == "") {
			return h, fmt.Errorf("%s: %s needs ssh, arch and ip", path, name)
		}
	}
	if h.LocalIP == "" || h.InsideCIDR == "" {
		return h, fmt.Errorf("%s: local_ip and inside_cidr are required", path)
	}
	return h, nil
}

const (
	remoteDir = "gomesh-e2e"
	labPort   = 4011 // fixed so the stale-connection test can match it
	relayPort = 4001

	portTCPEcho = 47101
	portUDPEcho = 47102
	portUDPPush = 47103
	portUDP6    = 47104 // UDP echo on [::1] only (lab host)
	portDenied  = 47105 // never allowed by inbound

	socksAuth   = "127.0.0.1:41080"
	socksDirect = "127.0.0.1:41081"
	tcpToLab    = "127.0.0.1:41082"
	exitViaNat  = "127.0.0.1:41083" // socks5-remote → nat's exit service
	dnsAddr     = "127.0.0.1:41053"
	socksEdge   = "127.0.0.1:41180"
	socksUser   = "e2e"
	socksPass   = "correct-horse"
)

type node struct {
	alias     string
	host      string // ssh host; "" = this host
	arch      string
	ipv6      string
	tags      []string
	endpoints []string
	relay     bool
	run       bool // started with the mesh
	ns        bool // started by a test inside a network namespace
	peerID    string
	group     string
}

func endpointsFor(ip string, port int) []string {
	return []string{fmt.Sprintf("/ip4/%s/tcp/%d", ip, port), fmt.Sprintf("/ip4/%s/udp/%d/quic-v1", ip, port)}
}

func topology(h hostsFile) []*node {
	return []*node{
		{alias: "local", arch: "amd64", ipv6: "fd00:e2e::a", tags: []string{"lab", "udpwall"}, run: true},
		{alias: "edge", arch: "amd64", ipv6: "fd00:e2e::2", tags: []string{"lab", "udpwall", "a-only"}, run: true},
		{alias: "lab", host: h.Lab.SSH, arch: h.Lab.Arch, ipv6: "fd00:e2e::3", tags: []string{"lab", "udpwall"}, endpoints: endpointsFor(h.Lab.IP, labPort), run: true},
		{alias: "relay-a", host: h.RelayA.SSH, arch: h.RelayA.Arch, ipv6: "fd00:e2e::5", tags: []string{"public"}, endpoints: endpointsFor(h.RelayA.IP, relayPort), relay: true, run: true},
		{alias: "relay-b", host: h.RelayB.SSH, arch: h.RelayB.Arch, ipv6: "fd00:e2e::6", tags: []string{"public"}, endpoints: endpointsFor(h.RelayB.IP, relayPort), relay: true, run: true},
		{alias: "relay-far", host: h.RelayFar.SSH, arch: h.RelayFar.Arch, ipv6: "fd00:e2e::7", tags: []string{"public", "avoid-a"}, endpoints: endpointsFor(h.RelayFar.IP, relayPort), relay: true, run: true},
		{alias: "nat", host: h.NAT.SSH, arch: h.NAT.Arch, ipv6: "fd00:e2e::8", tags: []string{"home", "avoid-ab"}, run: true},
		{alias: "ghost", ipv6: "fd00:e2e::9", tags: []string{"lab"}},
		{alias: "tun", arch: "amd64", ipv6: "fd00:e2e::b", tags: []string{"lab", "udpwall"}, ns: true},
	}
}

type suite struct {
	conf   hostsFile
	out    string // local work directory
	nodes  []*node
	byName map[string]*node
	hosts  []string // remote ssh hosts in use
	bin    map[string]string
	local  map[string]*exec.Cmd
	report *report
}

func (s *suite) n(alias string) *node { return s.byName[alias] }

func quoteList(items []string) string {
	q := make([]string, len(items))
	for i, item := range items {
		q[i] = fmt.Sprintf("%q", item)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

func (s *suite) registry(revision int, without ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "version: 1\nrevision: %d\nnetwork: {name: e2e, ipv6_prefix: 'fd00:e2e::/64', domain: mesh}\nnodes:\n", revision)
	for _, n := range s.nodes {
		if contains(without, n.alias) {
			continue
		}
		fmt.Fprintf(&b, "  %s:\n    peer_id: %s\n    ipv6: '%s'\n    tags: %s\n", n.alias, n.peerID, n.ipv6, quoteList(n.tags))
		if len(n.endpoints) > 0 {
			fmt.Fprintf(&b, "    endpoints: %s\n", quoteList(n.endpoints))
		}
		if n.relay {
			b.WriteString("    relay: {enabled: true}\n")
		}
	}
	fmt.Fprintf(&b, `underlay:
  rules:
    - name: udpwall-boundary
      match: {local_tags: [udpwall], remote_ip_not_in: ['%s']}
      deny_transports: [quic]
    - name: edge-relay-a-only
      match: {local_tags: [a-only], remote_ip_not_in: ['%s', '%s/32']}
      deny_transports: [tcp, quic]
    # Rules only match "remote not in"; denying one address takes every
    # IPv4 prefix around it (and so denies IPv6 too).
    - name: avoid-relay-a
      match: {local_tags: [avoid-a], remote_ip_not_in: %s}
      deny_transports: [tcp, quic]
    - name: avoid-relay-a-and-b
      match: {local_tags: [avoid-ab], remote_ip_not_in: %s}
      deny_transports: [tcp, quic]
relay_policy:
  classes:
    bulk: {allowed_tags: [public]}
    control: {allowed_tags: [public]}
`, s.conf.InsideCIDR, s.conf.InsideCIDR, s.conf.RelayA.IP,
		quoteList(ipv4Except(s.conf.RelayA.IP)), quoteList(ipv4Except(s.conf.RelayA.IP, s.conf.RelayB.IP)))
	return b.String()
}

// ipv4Except returns the IPv4 prefixes covering every address but ips.
func ipv4Except(ips ...string) []string {
	var excluded []netip.Addr
	for _, ip := range ips {
		excluded = append(excluded, netip.MustParseAddr(ip))
	}
	var out []string
	var walk func(p netip.Prefix)
	walk = func(p netip.Prefix) {
		inside := slices.ContainsFunc(excluded, p.Contains)
		switch {
		case !inside:
			out = append(out, p.String())
		case p.Bits() < 32:
			lower := netip.PrefixFrom(p.Addr(), p.Bits()+1)
			upperBytes := p.Addr().As4()
			bit := p.Bits()
			upperBytes[bit/8] |= 0x80 >> (bit % 8)
			walk(lower)
			walk(netip.PrefixFrom(netip.AddrFrom4(upperBytes), p.Bits()+1))
		}
	}
	walk(netip.MustParsePrefix("0.0.0.0/0"))
	return out
}

func (s *suite) config(n *node) string {
	var b strings.Builder
	fmt.Fprintf(&b, `node: {private_key: %s.key}
registry: {source: registry.yaml, cache: %s.cache.yaml}
control: {socket: %s.sock, group: %s}
cli: {policy: {allow_fwd: bulk}}
inbound:
  - {name: tcp, proto: tcp, ports: ['%d'], from_tags: [lab]}
  - {name: udp, proto: udp, ports: ['%d-%d'], from_tags: [lab]}
  - {name: svc, services: [echo, absent, internet], from_tags: [lab]}
services:
  - {name: echo, type: subprocess, command: [cat]}
  - {name: secret, type: subprocess, command: [cat]}
  - {name: internet, type: exit, allow_local: true}   # testExit echoes off nat's loopback; default denial is unit-tested
`, n.alias, n.alias, n.alias, n.group, portTCPEcho, portUDPEcho, portUDP6)
	switch n.alias {
	case "local":
		fmt.Fprintf(&b, `listeners:
  - {name: socks-auth, type: socks5, listen: '%s', auth: {type: userpass, credentials_file: users}, policy: {allow_fwd: bulk}}
  - {name: socks-direct, type: socks5, listen: '%s'}
  - {name: tcp-lab, type: tcp, listen: '%s', target: {peer: lab, port: %d}}
  - {name: via-nat, type: socks5-remote, listen: '%s', target: {peer: nat, service: internet}, policy: {allow_fwd: bulk}}
  - {name: dns, type: dns, listen: '%s'}
`, socksAuth, socksDirect, tcpToLab, portTCPEcho, exitViaNat, dnsAddr)
	case "edge":
		fmt.Fprintf(&b, "listeners:\n  - {name: socks, type: socks5, listen: '%s', policy: {allow_fwd: bulk}}\n", socksEdge)
	case "tun":
		fmt.Fprintf(&b, "listeners:\n  - {name: tun, type: tun, device: %s, policy: {allow_fwd: bulk}}\n", tunDevice)
	}
	return b.String()
}

// sh runs a shell command on host ("" = locally, in s.out) and returns stdout.
func (s *suite) sh(ctx context.Context, host, script string, stdin []byte) (string, error) {
	var cmd *exec.Cmd
	if host == "" {
		cmd = exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Dir = s.out
	} else {
		cmd = exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15", host, "cd "+remoteDir+" 2>/dev/null; "+script)
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.String(), fmt.Errorf("%s: %q: %w: %s", hostName(host), script, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func hostName(host string) string {
	if host == "" {
		return "local"
	}
	return host
}

func (s *suite) upload(ctx context.Context, host, name string, data []byte, mode string) error {
	_, err := s.sh(ctx, host, fmt.Sprintf("cat > %s.tmp && chmod %s %s.tmp && mv %s.tmp %s", name, mode, name, name, name), data)
	return err
}

func (s *suite) build(ctx context.Context) error {
	s.bin = make(map[string]string)
	for _, arch := range []string{"amd64", "arm64"} {
		for _, pkg := range []string{"gomesh/cmd/gomesh", "gomesh/e2e/gmtest"} {
			name := filepath.Base(pkg) + "-" + arch
			out := filepath.Join(s.out, "bin", name)
			cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", out, pkg)
			cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
			if output, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("build %s: %v\n%s", name, err, output)
			}
			s.bin[name] = out
		}
	}
	return nil
}

func (s *suite) gomesh(args ...string) *exec.Cmd {
	cmd := exec.Command(s.bin["gomesh-amd64"], args...)
	cmd.Dir = s.out
	return cmd
}

// prepare builds, generates identities and configuration, and installs
// everything on the hosts.
func (s *suite) prepare(ctx context.Context) error {
	if err := os.RemoveAll(s.out); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(s.out, "bin"), 0755); err != nil {
		return err
	}
	if err := s.build(ctx); err != nil {
		return err
	}
	for _, n := range s.nodes {
		output, err := s.gomesh("keygen", n.alias+".key").Output()
		if err != nil {
			return fmt.Errorf("keygen %s: %w", n.alias, err)
		}
		n.peerID = strings.TrimSpace(string(output))
	}
	groups := map[string]string{}
	for _, host := range append([]string{""}, s.hosts...) {
		g, err := s.sh(ctx, host, "id -gn", nil)
		if err != nil {
			return err
		}
		groups[host] = strings.TrimSpace(g)
	}
	for _, n := range s.nodes {
		n.group = groups[n.host]
		if n.ns {
			n.group = "root" // our own group, as mapped inside the user namespace
		}
	}
	if err := os.WriteFile(filepath.Join(s.out, "registry.yaml"), []byte(s.registry(1)), 0600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.out, "users"), []byte(socksUser+":"+socksPass+"\n"), 0600); err != nil {
		return err
	}
	for _, n := range s.nodes {
		if n.run || n.ns {
			if err := os.WriteFile(filepath.Join(s.out, n.alias+".yaml"), []byte(s.config(n)), 0600); err != nil {
				return err
			}
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, len(s.hosts))
	for i, host := range s.hosts {
		wg.Go(func() { errs[i] = s.install(ctx, host) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *suite) install(ctx context.Context, host string) error {
	s.stopHost(ctx, host)
	if _, err := s.sh(ctx, host, "rm -rf ~/"+remoteDir+" && mkdir -p ~/"+remoteDir, nil); err != nil {
		return err
	}
	arch := ""
	files := map[string][]byte{}
	registry, _ := os.ReadFile(filepath.Join(s.out, "registry.yaml"))
	files["registry.yaml"] = registry
	for _, n := range s.nodes {
		if n.host != host || !n.run {
			continue
		}
		arch = n.arch
		for _, suffix := range []string{".key", ".yaml"} {
			data, err := os.ReadFile(filepath.Join(s.out, n.alias+suffix))
			if err != nil {
				return err
			}
			files[n.alias+suffix] = data
		}
	}
	for name, data := range files {
		if err := s.upload(ctx, host, name, data, "600"); err != nil {
			return err
		}
	}
	for _, name := range []string{"gomesh", "gmtest"} {
		data, err := os.ReadFile(s.bin[name+"-"+arch])
		if err != nil {
			return err
		}
		if err := s.upload(ctx, host, name, data, "700"); err != nil {
			return err
		}
	}
	return nil
}

// startRemote starts a background process on host and records its pid.
func (s *suite) startRemote(ctx context.Context, host, name, command string) error {
	_, err := s.sh(ctx, host, fmt.Sprintf("nohup %s > %s.log 2>&1 < /dev/null & echo $! > %s.pid", command, name, name), nil)
	return err
}

func (s *suite) startHelpers(ctx context.Context) error {
	for _, host := range s.hosts {
		helpers := [][2]string{
			{"tcp-echo", fmt.Sprintf("127.0.0.1:%d", portTCPEcho)},
			{"udp-echo", fmt.Sprintf("127.0.0.1:%d", portUDPEcho)},
			{"udp-push", fmt.Sprintf("127.0.0.1:%d", portUDPPush)},
		}
		if host == s.conf.Lab.SSH {
			helpers = append(helpers, [2]string{"udp-echo", fmt.Sprintf("[::1]:%d", portUDP6)})
		}
		for i, h := range helpers {
			if err := s.startRemote(ctx, host, fmt.Sprintf("helper%d", i), "./gmtest helper "+h[0]+" "+h[1]); err != nil {
				return err
			}
		}
	}
	time.Sleep(time.Second)
	for _, host := range s.hosts {
		out, err := s.sh(ctx, host, "cat helper*.log", nil)
		if err != nil {
			return err
		}
		if strings.Count(out, "listening") < 3 || strings.Contains(out, "bind") {
			return fmt.Errorf("helpers on %s did not start:\n%s", host, out)
		}
	}
	return nil
}

func (s *suite) startDaemons(ctx context.Context) error {
	for _, relayFirst := range []bool{true, false} {
		for _, n := range s.nodes {
			if !n.run || n.relay != relayFirst {
				continue
			}
			if n.host != "" {
				if err := s.startRemote(ctx, n.host, n.alias, "./gomesh serve "+n.alias+".yaml"); err != nil {
					return err
				}
				continue
			}
			command := "exec ./bin/gomesh-amd64 serve " + n.alias + ".yaml"
			if n.alias == "edge" {
				// A low descriptor limit lets the flood test reach EMFILE.
				command = "ulimit -n 192 && " + command
			}
			cmd := exec.Command("sh", "-c", command)
			cmd.Dir = s.out
			logFile, err := os.Create(filepath.Join(s.out, n.alias+".log"))
			if err != nil {
				return err
			}
			cmd.Stdout, cmd.Stderr = logFile, logFile
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				return err
			}
			s.local[n.alias] = cmd
			// Recorded so that `gmtest stop` can find daemons left by -keep.
			if err := os.WriteFile(filepath.Join(s.out, n.alias+".pid"), fmt.Appendf(nil, "%d\n", cmd.Process.Pid), 0644); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *suite) stopHost(ctx context.Context, host string) {
	s.sh(ctx, host, "for f in *.pid; do [ -f \"$f\" ] && kill $(cat \"$f\") 2>/dev/null; done; rm -f *.pid; true", nil)
}

// teardown stops everything and copies the logs into s.out/logs.
func (s *suite) teardown() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s.sh(ctx, s.conf.Lab.SSH, "nft delete table inet gomesh_e2e 2>/dev/null; true", nil)
	for _, cmd := range s.local {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
	}
	s.stopHost(ctx, "") // daemons from an earlier -keep run, by pid file
	logs := filepath.Join(s.out, "logs")
	os.MkdirAll(logs, 0755)
	for _, host := range s.hosts {
		s.stopHost(ctx, host)
		out, err := s.sh(ctx, host, "for f in *.log; do echo \"=== $f\"; cat \"$f\"; done", nil)
		if err == nil {
			os.WriteFile(filepath.Join(logs, host+".log"), []byte(out), 0644)
		}
	}
	for _, cmd := range s.local {
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
}

// status returns alias's own status, read through its control socket.
func (s *suite) status(ctx context.Context, alias string) (map[string]any, error) {
	return s.readReport(ctx, alias, "status")
}

// metrics returns alias's own metrics (session counts, punch results).
func (s *suite) metrics(ctx context.Context, alias string) (map[string]any, error) {
	return s.readReport(ctx, alias, "metrics")
}

func (s *suite) readReport(ctx context.Context, alias, kind string) (map[string]any, error) {
	n := s.n(alias)
	var out string
	var err error
	if n.host == "" {
		cmd := s.gomesh(kind)
		cmd.Env = append(os.Environ(), "GOMESH_CONTROL_SOCKET="+alias+".sock")
		var b []byte
		b, err = cmd.Output()
		out = string(b)
	} else {
		out, err = s.sh(ctx, n.host, "GOMESH_CONTROL_SOCKET="+alias+".sock ./gomesh "+kind, nil)
	}
	if err != nil {
		return nil, err
	}
	var result struct {
		Nodes map[string]map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, fmt.Errorf("%s %s: %w", kind, alias, err)
	}
	for _, v := range result.Nodes {
		return v, nil
	}
	return nil, fmt.Errorf("%s %s: empty", kind, alias)
}

// hopCounts are sessions by number of relays (index 0 = direct).
type hopCounts [9]int

func routeCounts(status map[string]any) hopCounts {
	var counts hopCounts
	values, _ := status["sessions_by_hop_count"].([]any)
	for i := range min(len(counts), len(values)) {
		f, _ := values[i].(float64)
		counts[i] = int(f)
	}
	return counts
}

// waitReady waits until every non-relay node holds the relay reservations
// its underlay rules allow, and the relay links the rules allow are up.
func (s *suite) waitReady(ctx context.Context) error {
	want := map[string][]string{
		"local": {"relay-a", "relay-b"}, "edge": {"relay-a"},
		"lab": {"relay-a", "relay-b"}, "nat": {"relay-far"},
	}
	relays := []string{"relay-a", "relay-b", "relay-far"}
	links := map[string][]string{"relay-a": {"relay-b"}, "relay-b": {"relay-a", "relay-far"}, "relay-far": {"relay-b"}}
	deadline := time.Now().Add(90 * time.Second)
	for {
		var missing []string
		for alias, relays := range want {
			st, err := s.status(ctx, alias)
			if err != nil {
				missing = append(missing, alias+": "+err.Error())
				continue
			}
			res, _ := st["reservations"].(map[string]any)
			for _, relay := range relays {
				if _, ok := res[s.n(relay).peerID]; !ok {
					missing = append(missing, alias+"→"+relay)
				}
			}
		}
		for _, relay := range relays {
			st, err := s.status(ctx, relay)
			if err != nil {
				missing = append(missing, relay+": "+err.Error())
				continue
			}
			for _, other := range links[relay] {
				if !connected(st, s.n(other).peerID) {
					missing = append(missing, relay+"↔"+other)
				}
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("mesh not ready: %s", strings.Join(missing, ", "))
		}
		time.Sleep(2 * time.Second)
	}
}

func connected(status map[string]any, peerID string) bool {
	conns, _ := status["connections"].([]any)
	for _, c := range conns {
		m, _ := c.(map[string]any)
		if m["peer"] == peerID && m["mode"] == "direct" {
			return true
		}
	}
	return false
}

func contains(list []string, item string) bool {
	for _, v := range list {
		if v == item {
			return true
		}
	}
	return false
}
