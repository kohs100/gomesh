package mesh

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gomesh/internal/identity"
	"gomesh/internal/registry"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

// testPeers makes n peer IDs without writing keys anywhere useful.
func testPeers(t *testing.T, names ...string) map[string]peer.ID {
	t.Helper()
	ids := make(map[string]peer.ID)
	for _, name := range names {
		id, err := identity.Generate(filepath.Join(t.TempDir(), name+".key"))
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id
	}
	return ids
}

// A partial relay mesh: self–r1–r2–r3–target, with r1 and r3 not connected
// (and r4 attached to r1 only, never on a path). The walk must reach r3
// through [r1 r2] and find the 3-relay path; with a depth of 2 it must not.
func TestRelayWalkPartialMesh(t *testing.T) {
	ids := testPeers(t, "self", "r1", "r2", "r3", "r4", "target")
	var b strings.Builder
	b.WriteString("version: 1\nrevision: 1\nnetwork: {name: t, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n")
	for i, name := range []string{"self", "r1", "r2", "r3", "r4", "target"} {
		fmt.Fprintf(&b, "  %s: {peer_id: %s, ipv6: 'fd00::%d'", name, ids[name], i+2)
		if strings.HasPrefix(name, "r") {
			b.WriteString(", relay: {enabled: true}")
		}
		b.WriteString("}\n")
	}
	b.WriteString("relay_policy: {classes: {bulk: {allowed_tags: []}, control: {allowed_tags: []}}}\n")
	r, err := registry.Parse([]byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	links := map[string][]string{
		"r1": {"self", "r2", "r4"}, "r2": {"r1", "r3"}, "r3": {"r2", "target"}, "r4": {"r1"},
	}
	name := make(map[peer.ID]string)
	for n, id := range ids {
		name[id] = n
	}
	var mu sync.Mutex
	var probes []string
	probe := func(_ context.Context, id peer.ID, route []peer.ID) (nodeStatus, error) {
		var via []string
		for _, hop := range route {
			via = append(via, name[hop])
		}
		mu.Lock()
		probes = append(probes, fmt.Sprintf("%s via %v", name[id], via))
		mu.Unlock()
		var s nodeStatus
		for _, other := range links[name[id]] {
			s.Connections = append(s.Connections, connectionStatus{Peer: ids[other], Mode: "direct"})
		}
		s.Relay = &relayStatus{}
		return s, nil
	}
	connected := func() []peer.ID { return []peer.ID{ids["r1"]} }
	walkTo := func(w *relayWalk, target peer.ID, maxHops int) [][]string {
		var found [][]string
		for depth := 1; depth <= maxHops; depth++ {
			if !w.expand(context.Background(), depth, ids["self"], connected, probe) {
				break
			}
			for _, path := range w.paths(depth, target, "bulk") {
				var named []string
				for _, id := range path {
					named = append(named, name[id])
				}
				found = append(found, named)
			}
		}
		return found
	}

	w := newRelayWalk(r)
	if got := walkTo(w, ids["target"], 2); len(got) != 0 {
		t.Fatalf("depth 2 found %v", got)
	}
	got := walkTo(w, ids["target"], 3)
	if len(got) != 1 || !slices.Equal(got[0], []string{"r1", "r2", "r3"}) {
		t.Fatalf("paths %v, want [[r1 r2 r3]]", got)
	}
	slices.Sort(probes)
	want := []string{"r1 via []", "r2 via [r1]", "r3 via [r1 r2]", "r4 via [r1]"}
	if !slices.Equal(probes, want) {
		t.Fatalf("probes %v, want %v (each relay once, through the relay that reported it)", probes, want)
	}
	// A relay target is found the same way: r3 sits behind [r1 r2].
	if got := walkTo(w, ids["r3"], 3); len(got) != 1 || !slices.Equal(got[0], []string{"r1", "r2"}) {
		t.Fatalf("paths to relay r3 %v, want [[r1 r2]]", got)
	}
	if len(probes) != 4 {
		t.Fatalf("cached walk probed again: %v", probes)
	}
}

// Real nodes on loopback: a session over three relays, then a hole punch
// signaled through a forwarding path between two nodes that never knew
// each other's addresses.
func TestThreeRelayForwardAndPunch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	socketDir, err := os.MkdirTemp("", "gm-walk-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
	names := []string{"r1", "r2", "r3", "caller", "target"}
	ids := make(map[string]peer.ID)
	configs := make(map[string]Config)
	source := filepath.Join(dir, "registry.yaml")
	for _, name := range names {
		var c Config
		c.Node.Alias, c.Node.PrivateKey = name, filepath.Join(dir, name+".key")
		id, err := identity.Generate(c.Node.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id
		c.Registry.Source, c.Registry.Cache = source, filepath.Join(dir, name+".cache")
		c.Control.Socket = filepath.Join(socketDir, name+".sock")
		if name == "target" {
			c.Services = []Service{{Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}}}
			c.Inbound = []Rule{{Services: []string{"echo"}, FromPeers: []string{"caller"}}}
		}
		configs[name] = c
	}
	var b strings.Builder
	b.WriteString("version: 1\nrevision: 1\nnetwork: {name: t, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n")
	for i, name := range names {
		fmt.Fprintf(&b, "  %s:\n    peer_id: %s\n    ipv6: 'fd00::%d'\n", name, ids[name], i+2)
		if strings.HasPrefix(name, "r") {
			l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			port := l.Addr().(*net.TCPAddr).Port
			l.Close()
			fmt.Fprintf(&b, "    endpoints: [/ip4/127.0.0.1/tcp/%d]\n    relay: {enabled: true}\n", port)
		}
	}
	b.WriteString("relay_policy: {classes: {bulk: {allowed_tags: []}, control: {allowed_tags: []}}}\n")
	if err := os.WriteFile(source, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
	nodes := make(map[string]*Node)
	for _, name := range names {
		n, err := Start(ctx, configs[name])
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { n.Close() })
		nodes[name] = n
	}
	caller, target := nodes["caller"], nodes["target"]
	ready := func() bool {
		for _, a := range names {
			for _, r := range []string{"r1", "r2", "r3"} {
				if a != r && nodes[a].bestDirect(ids[r]) == nil {
					return false
				}
			}
		}
		return true
	}
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatal("relay connections were not established")
		case <-time.After(20 * time.Millisecond):
		}
	}

	path := []peer.ID{ids["r1"], ids["r2"], ids["r3"]}
	s, release, err := caller.forwardPath(ctx, ids["target"], "bulk", path)
	if err != nil {
		t.Fatalf("three-relay path: %v", err)
	}
	if err := writeHeader(s, sessionKind{serviceProtocol}); err != nil {
		t.Fatal(err)
	}
	if err := writeHeader(s, request{Service: "echo"}); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := readHeader(s, &reply); err != nil || reply.Code != okCode {
		t.Fatalf("admission over three relays: %+v, %v", reply, err)
	}
	if active := target.status().ActiveSessions; len(active) != 4 || active[3] != 1 {
		t.Fatalf("target's sessions by relay count: %v, want one over 3 relays", active)
	}
	payload := bytes.Repeat([]byte("three relays "), 1000)
	s.Write(payload)
	s.CloseWrite()
	echoed, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(echoed, payload) {
		t.Fatalf("echo over three relays: %d bytes, %v", len(echoed), err)
	}
	s.Close()
	release()

	if caller.bestDirect(ids["target"]) != nil {
		t.Fatal("caller and target are already connected")
	}
	allowed := punchAddrAllowed
	punchAddrAllowed = func(a ma.Multiaddr) bool { return true }
	defer func() { punchAddrAllowed = allowed }()
	if err := caller.fwdPunch(ctx, ids["target"]); err != nil {
		t.Fatalf("fwd punch: %v", err)
	}
	if caller.bestDirect(ids["target"]) == nil {
		t.Fatal("no direct connection after fwd punch")
	}
}
