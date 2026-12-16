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

// A session to the node itself (as a TUN client reaching its own overlay
// address would open) reaches a local port without an inbound rule, but a
// service still needs one.
func TestSelfSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	socketDir, err := os.MkdirTemp("", "gm-self-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
	var c Config
	c.Node.Alias, c.Node.PrivateKey = "a", filepath.Join(dir, "a.key")
	id, err := identity.Generate(c.Node.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	c.Registry.Source, c.Registry.Cache = filepath.Join(dir, "registry.yaml"), filepath.Join(dir, "a.cache")
	c.Control.Socket = filepath.Join(socketDir, "a.sock")
	c.Services = []Service{{Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}}}
	registry := fmt.Sprintf("version: 1\nrevision: 1\nnetwork: {name: t, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n  a: {peer_id: %s, ipv6: 'fd00::2'}\n", id)
	if err := os.WriteFile(c.Registry.Source, []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	n, err := Start(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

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
	s, done, err := n.openSession(ctx, "a", request{Port: port}, "")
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
	if _, _, err := n.openSession(ctx, "a", request{Service: "echo"}, ""); err == nil || err.Error() != deniedCode {
		t.Fatalf("self service without an inbound rule: %v, want %s", err, deniedCode)
	}
}
