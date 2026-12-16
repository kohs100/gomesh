package mesh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gomesh/internal/identity"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

// dial --nodaemon: an outbound-only node reaches a daemon's service with
// the same results the control socket would give, serves nothing itself,
// and refuses to run while another process on this host holds its key.
func TestDialNoDaemon(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	aKey, bKey := filepath.Join(dir, "a.key"), filepath.Join(dir, "b.key")
	aID, err := identity.Generate(aKey)
	if err != nil {
		t.Fatal(err)
	}
	bID, err := identity.Generate(bKey)
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "registry.yaml")
	data := fmt.Sprintf("version: 1\nrevision: 1\nnetwork: {name: t, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n  a: {peer_id: %s, ipv6: 'fd00::10'}\n  b: {peer_id: %s, ipv6: 'fd00::2'}\n", aID, bID)
	if err := os.WriteFile(source, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	makeConfig := func(name, key string) Config {
		var c Config
		c.Node.Alias, c.Node.PrivateKey = name, key
		c.Registry.Source, c.Registry.Cache = source, filepath.Join(dir, name+".cache")
		return c
	}
	bConfig := makeConfig("b", bKey)
	bConfig.Services = []Service{
		{Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}},
		{Name: "closed", Type: "subprocess", Command: []string{"/bin/cat"}},
	}
	bConfig.Inbound = []Rule{{Services: []string{"echo"}, FromPeers: []string{"a"}}}
	b, err := Start(ctx, bConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	aConfig := makeConfig("a", aKey)
	// Whatever the config says, an outbound node serves none of it.
	aConfig.Services = []Service{{Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}}}
	aConfig.Inbound = []Rule{{Services: []string{"echo"}, FromPeers: []string{"b"}}}
	a, err := StartOutbound(ctx, aConfig)
	if err != nil {
		t.Fatal(err)
	}
	a.host.Peerstore().AddAddrs(bID, b.host.Addrs(), peerstore.TempAddrTTL)

	payload := bytes.Repeat([]byte("borg "), 50000)
	var out bytes.Buffer
	if err := a.dialService(ctx, "b", "echo", bytes.NewReader(payload), &out); err != nil {
		t.Fatalf("dial echo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("echo returned %d bytes, want %d", out.Len(), len(payload))
	}
	for service, code := range map[string]string{"closed": "DENIED", "absent": "DENIED"} {
		var failure *DialError
		if err := a.dialService(ctx, "b", service, strings.NewReader(""), &out); !errors.As(err, &failure) || failure.Code != code {
			t.Errorf("dial %s: %v, want %s", service, err, code)
		}
	}
	// a is connected to b now, yet b can't open a session to it.
	b.host.Peerstore().AddAddrs(aID, a.host.Addrs(), peerstore.TempAddrTTL)
	if _, _, err := b.openSession(ctx, "a", request{Service: "echo"}, "", false); err == nil {
		t.Fatal("outbound node served a session")
	}

	if _, err := StartOutbound(ctx, aConfig); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second process with a's key: %v", err)
	}
	if _, err := Start(ctx, bConfig); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("second daemon with b's key: %v", err)
	}
	a.Close()
	again, err := StartOutbound(ctx, aConfig)
	if err != nil {
		t.Fatalf("key still locked after close: %v", err)
	}
	again.Close()
}

// A target reachable only through a relay: a fresh outbound node has no
// relay connection when it starts, so it must wait for one before the
// session can take any path (DCUtR or fwd).
func TestDialNoDaemonThroughRelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	source := filepath.Join(dir, "mesh.yaml")
	configs := make(map[string]Config)
	ids := make(map[string]string)
	for _, name := range []string{"relay", "caller", "target"} {
		var c Config
		c.Node.Alias, c.Node.PrivateKey = name, filepath.Join(dir, name+".key")
		id, err := identity.Generate(c.Node.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id.String()
		c.Registry.Source, c.Registry.Cache = source, filepath.Join(dir, name+".cache")
		configs[name] = c
	}
	target := configs["target"]
	target.Services = []Service{{Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}}}
	target.Inbound = []Rule{{Services: []string{"echo"}, FromPeers: []string{"caller"}}}
	configs["target"] = target
	caller := configs["caller"]
	caller.CLI.Policy.AllowFwd = "bulk"
	port := loopbackPort(t)
	data := fmt.Sprintf(`version: 1
revision: 1
network: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}
nodes:
  relay:
    peer_id: %s
    ipv6: 'fd00::10'
    endpoints: [/ip4/127.0.0.1/tcp/%d]
    relay: {enabled: true}
  caller: {peer_id: %s, ipv6: 'fd00::2'}
  target: {peer_id: %s, ipv6: 'fd00::3'}
relay_policy:
  classes:
    bulk: {allowed_tags: []}
    control: {allowed_tags: []}
`, ids["relay"], port, ids["caller"], ids["target"])
	if err := os.WriteFile(source, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"relay", "target"} {
		n, err := Start(ctx, configs[name])
		if err != nil {
			t.Fatal(err)
		}
		defer n.Close()
		if name == "target" {
			relayID, _ := peer.Decode(ids["relay"])
			n.waitUntil(ctx, 10*time.Second, func() bool { return n.bestDirect(relayID) != nil })
		}
	}
	var out bytes.Buffer
	if err := DialServiceNoDaemon(ctx, caller, "target", "echo", strings.NewReader("via relay"), &out); err != nil {
		t.Fatalf("dial through relay: %v", err)
	}
	if out.String() != "via relay" {
		t.Fatalf("echo: %q", out.String())
	}
}

func loopbackPort(t *testing.T) int {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}
