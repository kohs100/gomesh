package mesh

import (
	"context"
	"crypto/sha256"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestWatchIdleExtendsOnActivity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	expired := make(chan time.Time, 1)
	start := time.Now()
	touch := watchIdle(ctx, 100*time.Millisecond, func() { expired <- time.Now() })
	for range 5 {
		time.Sleep(40 * time.Millisecond)
		touch()
	}
	select {
	case at := <-expired:
		if at.Sub(start) < 250*time.Millisecond {
			t.Fatalf("expired after %v despite activity", at.Sub(start))
		}
	case <-time.After(time.Second):
		t.Fatal("never expired after activity stopped")
	}
}

func TestSocksAuthFullTableAdmitsValidCredentials(t *testing.T) {
	a := &socksAuth{keys: map[[32]byte][32]byte{sha256.Sum256([]byte("u")): sha256.Sum256([]byte("p"))},
		failures: make(map[netip.Addr]authFailures)}
	for i := range maxAuthFailures {
		ip := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		a.check(ip, []byte("u"), []byte("wrong"))
	}
	fresh := netip.MustParseAddr("192.0.2.1")
	if !a.check(fresh, []byte("u"), []byte("p")) {
		t.Fatal("valid credentials rejected while failure table is full")
	}
	if a.check(fresh, []byte("u"), []byte("wrong")) {
		t.Fatal("invalid credentials accepted")
	}
}

func TestSocksAuthGroupsIPv6By64(t *testing.T) {
	a := &socksAuth{keys: map[[32]byte][32]byte{sha256.Sum256([]byte("u")): sha256.Sum256([]byte("p"))},
		failures: make(map[netip.Addr]authFailures)}
	for i := range 5 {
		ip := netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 15: byte(i + 1)})
		a.check(ip, []byte("u"), []byte("wrong"))
	}
	if len(a.failures) != 1 {
		t.Fatalf("got %d entries for one /64, want 1", len(a.failures))
	}
}

func TestRuleWithPortsRequiresProto(t *testing.T) {
	c := Config{Inbound: []Rule{{Name: "web", Ports: []string{"8080"}, FromPeers: []string{"x"}}}}
	c.Node.Alias, c.Node.PrivateKey, c.Control.Socket = "a", "k", "s"
	if err := c.validate(); err == nil {
		t.Fatal("rule with ports but no proto was accepted")
	}
}

func TestUDPBackendSwitchesToIPv6Loopback(t *testing.T) {
	server, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	defer server.Close()
	port := uint16(server.LocalAddr().(*net.UDPAddr).Port)
	if probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)}); err == nil {
		probe.Close() // the port is free on IPv4, as the test needs
	} else {
		t.Skip("port also taken on IPv4")
	}
	b, err := dialUDPBackend(port)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	if len(b.conns) != 2 {
		t.Skip("could not dial both loopbacks")
	}
	b.write([]byte("first")) // lost: 127.0.0.1 answers with port-unreachable
	buf := make([]byte, 16)
	b.conns[0].SetReadDeadline(time.Now().Add(time.Second))
	if _, err := b.conns[0].Read(buf); err == nil {
		t.Fatal("expected ICMP refusal on IPv4")
	}
	b.refused(0)
	b.write([]byte("second"))
	server.SetReadDeadline(time.Now().Add(time.Second))
	count, _, err := server.ReadFromUDP(buf)
	if err != nil || string(buf[:count]) != "second" {
		t.Fatalf("IPv6 backend got %q, %v", buf[:count], err)
	}
}

func TestMaxRelayHopsDefaultAndRange(t *testing.T) {
	c := Config{}
	c.Node.Alias, c.Node.PrivateKey, c.Control.Socket = "a", "a.key", "a.sock"
	if err := c.validate(); err != nil || c.Forwarding.MaxRelayHops != defaultMaxRelayHops {
		t.Fatalf("default: %d, %v", c.Forwarding.MaxRelayHops, err)
	}
	for _, bad := range []int{-1, protocolMaxRelays + 1} {
		c.Forwarding.MaxRelayHops = bad
		if err := c.validate(); err == nil {
			t.Fatalf("max_relay_hops %d accepted", bad)
		}
	}
}

func TestTUNListenerValidation(t *testing.T) {
	cases := []struct {
		listeners []Listener
		ok        bool
	}{
		{[]Listener{{Name: "t", Type: "tun", Device: "gomesh0"}}, true},
		{[]Listener{{Name: "t", Type: "tun"}}, false},
		{[]Listener{{Name: "t", Type: "tun", Device: "gomesh0", Listen: "127.0.0.1:1"}}, false},
		{[]Listener{{Name: "t", Type: "tun", Device: "a-name-that-is-too-long"}}, false},
		{[]Listener{{Name: "t", Type: "tun", Device: "a"}, {Name: "u", Type: "tun", Device: "b"}}, false},
		{[]Listener{{Name: "s", Type: "socks5", Listen: "127.0.0.1:1", Device: "gomesh0"}}, false},
	}
	for i, c := range cases {
		if err := validateListeners(c.listeners); (err == nil) != c.ok {
			t.Errorf("case %d: %v", i, err)
		}
	}
}
