package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gomesh/internal/identity"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"
)

func TestMaintainedRelayAndReservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	source := filepath.Join(dir, "mesh.yaml")
	nodes := make(map[string]Config)
	ids := make(map[string]peer.ID)
	for _, name := range []string{"relay", "caller", "target"} {
		var c Config
		c.Node.Alias = name
		c.Node.PrivateKey = filepath.Join(dir, name+".key")
		id, err := identity.Generate(c.Node.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id
		c.Registry.Source, c.Registry.Cache = source, filepath.Join(dir, name+".cache")
		c.Control.Socket = filepath.Join(dir, name+".sock")
		if name == "target" {
			c.Services = []Service{{Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}}}
			c.Inbound = []Rule{{Services: []string{"echo"}, FromPeers: []string{"caller"}}}
		}
		nodes[name] = c
	}

	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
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
`, ids["relay"], port, ids["caller"], ids["target"])
	if err := os.WriteFile(source, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	start := func(name string) *Node {
		t.Helper()
		n, err := Start(ctx, nodes[name])
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { n.Close() })
		return n
	}
	r := start("relay")
	caller, target := start("caller"), start("target")
	for caller.bestDirect(r.host.ID()) == nil || target.bestDirect(r.host.ID()) == nil {
		select {
		case <-ctx.Done():
			t.Fatal("relay connections were not established")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !target.host.ConnManager().IsProtected(r.host.ID(), relayProtection) {
		t.Fatal("relay connection is unprotected")
	}
	circuit := ma.StringCast("/p2p/" + r.host.ID().String() + "/p2p-circuit")
	caller.host.Peerstore().AddAddr(target.host.ID(), circuit, peerstore.TempAddrTTL)
	var conn network.Conn
	for {
		attempt, stop := context.WithTimeout(ctx, time.Second)
		conn, err = caller.host.Network().DialPeer(network.WithAllowLimitedConn(attempt, "test circuit"), target.host.ID())
		stop()
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("target reservation was unavailable: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if isDirect(conn) || !conn.Stat().Limited {
		t.Fatalf("expected a limited circuit connection, got %s", conn.RemoteMultiaddr())
	}
	channel, release, err := caller.openForward(ctx, target.host.ID(), "bulk", serviceProtocol)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer channel.Close()
	if err := writeHeader(channel, request{Service: "echo"}); err != nil {
		t.Fatal(err)
	}
	var result response
	if err := readHeader(channel, &result); err != nil || result.Code != okCode {
		t.Fatalf("forwarded admission: %+v, %v", result, err)
	}
	payload := []byte("forwarded\x00data")
	if _, err := channel.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := channel.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(channel)
	if err != nil || !bytes.Equal(reply, payload) {
		t.Fatalf("forwarded echo: %q, %v", reply, err)
	}

	registered, err := json.Marshal(target.status())
	if err != nil {
		t.Fatal(err)
	}
	view, err := decodeStatus(bytes.NewReader(registered))
	if err != nil || view.Reservations[r.host.ID().String()].IsZero() {
		t.Fatalf("reservation status after JSON round trip: %+v, %v", view.Reservations, err)
	}

	prior := target.bestDirect(r.host.ID()).ID()
	if err := target.host.Network().ClosePeer(r.host.ID()); err != nil {
		t.Fatal(err)
	}
	firstExpiry := view.Reservations[r.host.ID().String()]
	for {
		current := target.bestDirect(r.host.ID())
		if current != nil && current.ID() != prior {
			refreshed := target.status().Reservations[r.host.ID().String()]
			if !refreshed.IsZero() && !refreshed.Before(firstExpiry) {
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("did not recover connection and reservation after disconnect")
		case <-time.After(20 * time.Millisecond):
		}
	}

}
