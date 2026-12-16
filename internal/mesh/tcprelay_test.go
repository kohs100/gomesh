package mesh

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gomesh/internal/identity"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

func loopbackUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// port is the TCP or UDP port of addr, as text.
func port(addr ma.Multiaddr) string {
	for _, code := range []int{ma.P_TCP, ma.P_UDP} {
		if value, err := addr.ValueForProtocol(code); err == nil {
			return value
		}
	}
	return ""
}

type tcpRoleMesh struct {
	ctx    context.Context
	relays []peer.ID            // sorted, the order maintain sees them in
	ports  map[peer.ID][]string // each relay's TCP and UDP endpoint ports
	client *Node
}

// startTCPRoleMesh starts relays with TCP and QUIC endpoints on loopback,
// then a plain node whose route lookups answer route(mesh, addr).
func startTCPRoleMesh(t *testing.T, relays int, route func(m *tcpRoleMesh, addr ma.Multiaddr) bool) *tcpRoleMesh {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	m := &tcpRoleMesh{ctx: ctx, ports: make(map[peer.ID][]string)}
	prior := routable
	routable = func(addr ma.Multiaddr) bool { return route(m, addr) }
	t.Cleanup(func() { routable = prior })
	dir := t.TempDir()
	source := filepath.Join(dir, "mesh.yaml")
	configs := make(map[string]Config)
	var b strings.Builder
	b.WriteString("version: 1\nrevision: 1\nnetwork: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n")
	for i := 0; i <= relays; i++ {
		name := fmt.Sprintf("r%d", i)
		if i == relays {
			name = "client"
		}
		var c Config
		c.Node.PrivateKey = filepath.Join(dir, name+".key")
		id, err := identity.Generate(c.Node.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		c.Registry.Source, c.Registry.Cache = source, filepath.Join(dir, name+".cache")
		configs[name] = c
		fmt.Fprintf(&b, "  %s:\n    peer_id: %s\n    ipv6: 'fd00::%d'\n", name, id, i+2)
		if name != "client" {
			tcp, udp := loopbackPort(t), loopbackUDPPort(t)
			m.relays = append(m.relays, id)
			m.ports[id] = []string{fmt.Sprint(tcp), fmt.Sprint(udp)}
			fmt.Fprintf(&b, "    endpoints: [/ip4/127.0.0.1/tcp/%d, /ip4/127.0.0.1/udp/%d/quic-v1]\n    relay: {enabled: true}\n", tcp, udp)
		}
	}
	slices.Sort(m.relays)
	if err := os.WriteFile(source, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	for name, c := range configs {
		if name == "client" {
			continue
		}
		n, err := Start(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { n.Close() })
	}
	client, err := Start(ctx, configs["client"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	m.client = client
	return m
}

func (m *tcpRoleMesh) wait(t *testing.T, what string, ready func() bool) {
	t.Helper()
	for !ready() {
		select {
		case <-m.ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// The relay maintain tries first has no route from this host (an
// IPv6-only relay seen from a host without IPv6): the TCP role goes to the
// next relay from the start. Before, it went to the unreachable relay and
// then to one already connected over QUIC, and no TCP connection was ever
// made, so the node never learned its TCP address.
func TestTCPRelaySkipsUnroutable(t *testing.T) {
	m := startTCPRoleMesh(t, 2, func(m *tcpRoleMesh, addr ma.Multiaddr) bool {
		return len(m.relays) == 0 || !slices.Contains(m.ports[m.relays[0]], port(addr))
	})
	second := m.relays[1]
	m.wait(t, "a TCP connection to the routable relay", func() bool { return m.client.directTCP(second) })
	if m.client.directTCP(m.relays[0]) {
		t.Fatal("took TCP to the relay without a route")
	}
	if !m.client.relaysConnected() {
		t.Fatal("relaysConnected waits for a relay this host has no route to")
	}
}

// The TCP role reaches a relay already connected over QUIC: that relay is
// reconnected over TCP, and its reservation comes back.
func TestTCPRelayReconnectsQUICRelay(t *testing.T) {
	var tcpRoute atomic.Bool
	m := startTCPRoleMesh(t, 1, func(m *tcpRoleMesh, addr ma.Multiaddr) bool {
		return tcpRoute.Load() || !hasProtocol(addr, ma.P_TCP)
	})
	relay := m.relays[0]
	m.wait(t, "a QUIC relay connection with a reservation", func() bool {
		_, reserved := m.client.observability.reservations.Load(relay)
		return m.client.bestDirect(relay) != nil && reserved
	})
	if m.client.directTCP(relay) {
		t.Fatal("took TCP while it had no route")
	}
	tcpRoute.Store(true)
	start := time.Now()
	m.wait(t, "the relay reconnected over TCP", func() bool { return m.client.directTCP(relay) })
	// The first reconnect must take TCP: a retry comes only after a backoff.
	if elapsed := time.Since(start); elapsed > 2*relayPoll {
		t.Fatalf("TCP took %v: the first reconnect did not use TCP", elapsed)
	}
	m.wait(t, "the reservation renewed", func() bool {
		_, reserved := m.client.observability.reservations.Load(relay)
		return reserved
	})
}
