package mesh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tun listener, end to end on one node: the test re-runs itself inside
// a pasta network namespace (no root needed), provisions gomesh0 there the
// way deploy/install-root.sh does, and checks that
//   - a connection to the node's own overlay address reaches a local port,
//   - a connection that can't be served is refused (RST answering the SYN),
//     not accepted and then closed,
//   - deleting the device makes the listener fail instead of hanging.
func TestTUNListener(t *testing.T) {
	if os.Getenv("GOMESH_TUN_NETNS") == "" {
		if _, err := exec.LookPath("pasta"); err != nil {
			t.Skip("pasta not installed")
		}
		cmd := exec.Command("pasta", "--config-net", "--quiet", "--", os.Args[0], "-test.run=^TestTUNListener$", "-test.v", "-test.count=1")
		cmd.Env = append(os.Environ(), "GOMESH_TUN_NETNS=1")
		out, err := cmd.CombinedOutput()
		if bytes.Contains(out, []byte("--- SKIP")) {
			t.Skipf("in namespace: %s", out)
		}
		if err != nil {
			t.Fatalf("in namespace: %v\n%s", err, out)
		}
		return
	}
	for _, cmd := range [][]string{
		{"ip", "tuntap", "add", "dev", "gomesh0", "mode", "tun", "user", strconv.Itoa(os.Getuid())},
		{"ip", "link", "set", "gomesh0", "mtu", "1280", "up"},
		{"ip", "-6", "addr", "add", "fd00::/128", "dev", "gomesh0", "nodad"},
		{"ip", "-6", "route", "add", "fd00::/64", "dev", "gomesh0"},
	} {
		if out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
			if cmd[1] == "tuntap" {
				t.Skipf("cannot create a TUN device here: %v %s", err, out)
			}
			t.Fatalf("%v: %v %s", cmd, err, out)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	n := startSolo(t, ctx, []Listener{{Name: "tun", Type: "tun", Device: "gomesh0"}})
	served := make(chan error, 1)
	go func() { served <- n.ServeListeners(ctx) }()

	echo, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			conn, err := echo.AcceptTCP()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); io.Copy(conn, conn) }()
		}
	}()
	port := echo.Addr().(*net.TCPAddr).Port
	self := netip.AddrPortFrom(netip.MustParseAddr("fd00::2"), uint16(port)).String()
	var conn net.Conn
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		if conn, err = net.DialTimeout("tcp", self, time.Second); err == nil || time.Since(start) > 10*time.Second {
			break
		}
	}
	if err != nil {
		t.Fatalf("own overlay address: %v", err)
	}
	conn.Write([]byte("to myself"))
	conn.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(conn)
	conn.Close()
	if string(got) != "to myself" {
		t.Fatalf("echo through tun: %q, %v", got, err)
	}

	closed, _ := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	closedPort := closed.Addr().(*net.TCPAddr).Port
	closed.Close()
	for name, addr := range map[string]string{
		"closed local port": netip.AddrPortFrom(netip.MustParseAddr("fd00::2"), uint16(closedPort)).String(),
		"unknown address":   "[fd00::99]:80",
	} {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err == nil {
			conn.Close()
			t.Fatalf("%s: connected, want refused", name)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("%s: %v, want connection refused", name, err)
		}
	}

	if out, err := exec.Command("ip", "link", "del", "gomesh0").CombinedOutput(); err != nil {
		t.Fatalf("delete device: %v %s", err, out)
	}
	select {
	case err := <-served:
		if err == nil || !strings.Contains(err.Error(), "gomesh0") {
			t.Fatalf("listener after device deletion: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listener kept running after its device was deleted")
	}
}

func TestHostAddrs(t *testing.T) {
	var a hostAddrs
	if !a.has(netip.MustParseAddr("127.0.0.1")) || !a.has(netip.MustParseAddr("::1")) {
		t.Fatal("loopback not seen as a host address")
	}
	if a.has(netip.MustParseAddr("2001:db8::7")) {
		t.Fatal("documentation address seen as a host address")
	}
}

func TestLoopbackListen(t *testing.T) {
	for listen, want := range map[string]bool{
		"127.0.0.1:1080": true, "[::1]:1080": true, "localhost:1080": true,
		"0.0.0.0:1080": false, "192.168.1.5:1080": false, ":1080": false, "[::]:1080": false,
	} {
		if loopbackListen(listen) != want {
			t.Errorf("loopbackListen(%q) = %v", listen, !want)
		}
	}
}
