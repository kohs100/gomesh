package mesh

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gomesh/internal/identity"
)

// startSolo starts a node "a" alone in its registry (overlay fd00::/64,
// address fd00::2) with an "echo" service and the given listeners.
func startSolo(t *testing.T, ctx context.Context, listeners []Listener) *Node {
	t.Helper()
	dir := t.TempDir()
	socketDir, err := os.MkdirTemp("", "gm-self-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	var c Config
	c.Node.Alias, c.Node.PrivateKey = "a", filepath.Join(dir, "a.key")
	id, err := identity.Generate(c.Node.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	c.Registry.Source, c.Registry.Cache = filepath.Join(dir, "registry.yaml"), filepath.Join(dir, "a.cache")
	c.Control.Socket = filepath.Join(socketDir, "a.sock")
	c.Services = []Service{{Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}}}
	c.Listeners = listeners
	registry := fmt.Sprintf("version: 1\nrevision: 1\nnetwork: {name: t, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n  a: {peer_id: %s, ipv6: 'fd00::2'}\n", id)
	if err := os.WriteFile(c.Registry.Source, []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	n, err := Start(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	return n
}

// A session to the node itself from a client on this host (as a TUN client
// reaching its own overlay address would open) reaches a local port without
// an inbound rule, but a service still needs one. From a frontend that takes
// remote clients (a SOCKS listener on a LAN address), the port needs a rule
// too.
func TestSelfSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n := startSolo(t, ctx, nil)

	echo, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		conn, err := echo.AcceptTCP()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(conn, conn)
	}()
	port := uint16(echo.Addr().(*net.TCPAddr).Port)
	if _, _, err := n.openSession(ctx, "a", request{Port: port}, "", false); err == nil || err.Error() != deniedCode {
		t.Fatalf("self port from a non-local frontend without an inbound rule: %v, want %s", err, deniedCode)
	}
	s, done, err := n.openSession(ctx, "a", request{Port: port}, "", true)
	if err != nil {
		t.Fatalf("self TCP session: %v", err)
	}
	defer done()
	payload := []byte("to myself")
	s.Write(payload)
	s.CloseWrite()
	got, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("self echo: %q, %v", got, err)
	}
	s.Close()
	if n.observability.routes[0].Load() != 1 {
		t.Fatalf("self session not counted as direct")
	}
	if _, _, err := n.openSession(ctx, "a", request{Service: "echo"}, "", true); err == nil || err.Error() != deniedCode {
		t.Fatalf("self service without an inbound rule: %v, want %s", err, deniedCode)
	}
}
