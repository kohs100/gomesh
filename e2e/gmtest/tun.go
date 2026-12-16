package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The TUN path: the daemon's own tun listener, set up the way the root
// install script provisions a host, inside a pasta network namespace (so
// no root is needed). An unmodified client reaches overlay addresses
// through the device and the "tun" node turns its traffic into sessions.
//
//	[pasta namespace]  client → gomesh0 (fd00:e2e::/64, ::) → gomesh serve tun.yaml → relays …
//
// pasta forwards the namespace's loopback ports to ports bound on the
// host (rescanned every second): the self-address checks reach the host's
// echo backends that way, and name lookups reach local's DNS listener.

const tunDevice = "gomesh0"

type tunTarget struct {
	Alias string `json:"alias"`
	IPv6  string `json:"ipv6"`
}

type tunResult struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// tunClient runs inside the namespace and prints one JSON result per line.
func tunClient(args []string) error {
	flags := flag.NewFlagSet("tun-client", flag.ExitOnError)
	gomesh := flags.String("gomesh", "", "gomesh binary")
	prefix := flags.String("prefix", "", "overlay prefix")
	self := flags.String("self", "", "the tun node's own overlay address")
	targetsJSON := flags.String("targets", "", "JSON list of targets")
	flags.Parse(args)
	var targets []tunTarget
	if err := json.Unmarshal([]byte(*targetsJSON), &targets); err != nil {
		return err
	}
	// What the root install script does on a real host.
	tunAddr := netip.MustParsePrefix(*prefix).Masked().Addr().String()
	for _, cmd := range [][]string{
		{"ip", "tuntap", "add", "dev", tunDevice, "mode", "tun", "user", fmt.Sprint(os.Getuid())},
		{"ip", "link", "set", tunDevice, "mtu", "1280", "up"},
		{"ip", "-6", "addr", "add", tunAddr + "/128", "dev", tunDevice, "nodad"},
		{"ip", "-6", "route", "add", *prefix, "dev", tunDevice},
	} {
		if out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %v %s", cmd, err, out)
		}
	}
	// Backends for the self-address checks: the tun node serves its own
	// overlay address from loopback inside this namespace.
	for _, kind := range []string{"tcp-echo", "udp-echo"} {
		port := portTCPEcho
		if kind == "udp-echo" {
			port = portUDPEcho
		}
		go helper([]string{kind, fmt.Sprintf("127.0.0.1:%d", port)})
	}
	daemon := exec.Command(*gomesh, "serve", "tun.yaml")
	daemon.Stdout, daemon.Stderr = os.Stderr, os.Stderr
	if err := daemon.Start(); err != nil {
		return err
	}
	defer func() { daemon.Process.Signal(syscall.SIGTERM); daemon.Wait() }()
	// Ready once the node holds a relay reservation (it can then be reached
	// and can reach others).
	ready := false
	for start := time.Now(); time.Since(start) < 60*time.Second && !ready; time.Sleep(time.Second) {
		status := exec.Command(*gomesh, "status")
		status.Env = append(os.Environ(), "GOMESH_CONTROL_SOCKET=tun.sock")
		out, err := status.Output()
		var result struct {
			Nodes map[string]struct {
				Reservations map[string]any `json:"reservations"`
			} `json:"nodes"`
		}
		if err == nil && json.Unmarshal(out, &result) == nil {
			for _, n := range result.Nodes {
				ready = len(n.Reservations) > 0
			}
		}
	}
	if !ready {
		return fmt.Errorf("tun node did not get a relay reservation within 60s")
	}
	emit := func(name string, detail string, err error) {
		r := tunResult{Name: name, OK: err == nil, Detail: detail}
		if err != nil {
			r.Detail = strings.TrimSpace(detail + " " + err.Error())
		}
		line, _ := json.Marshal(r)
		fmt.Println(string(line))
	}
	targets = append(targets, tunTarget{"self", *self})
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
		s.bin["gmtest-amd64"], "tun-client", "-gomesh", s.bin["gomesh-amd64"],
		"-prefix", "fd00:e2e::/64", "-self", s.n("tun").ipv6, "-targets", string(spec))
	cmd.Dir = s.out
	logFile, err := os.Create(filepath.Join(s.out, "tun.log"))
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
