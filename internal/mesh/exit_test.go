package mesh

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gomesh/internal/identity"
	"gomesh/internal/registry"

	"github.com/libp2p/go-libp2p/core/peerstore"
)

// Only a service rule grants an exit service; a port rule for the same port
// or the node's own alias does not.
func TestExitRequiresServiceRule(t *testing.T) {
	c := Config{Inbound: []Rule{{Proto: protocols{"tcp"}, Ports: []string{"80"}, FromPeers: []string{"a"}}}}
	c.Node.Alias = "self"
	c.Services = []Service{{Name: "internet", Type: "exit"}}
	c.Node.PrivateKey, c.Control.Socket = "k", "s"
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	exit := request{Service: "internet", Host: "example.com", Port: 80}
	if c.allows("a", registry.Node{}, exit, false) || c.allows("self", registry.Node{}, exit, true) {
		t.Fatal("exit granted without a service rule")
	}
	if !c.allows("a", registry.Node{}, request{Port: 80}, false) || !c.allows("self", registry.Node{}, request{Port: 80}, true) {
		t.Fatal("port rule or self port no longer granted")
	}
	c.Inbound = append(c.Inbound, Rule{Services: []string{"internet"}, FromPeers: []string{"a"}})
	if !c.allows("a", registry.Node{}, exit, false) {
		t.Fatal("service rule does not grant exit")
	}
	for _, bad := range []Service{{Name: "x", Type: "exit", Command: []string{"/bin/cat"}}, {Name: "x", Type: "subprocess"}} {
		c.Services = []Service{bad}
		if c.validate() == nil {
			t.Fatalf("accepted service %+v", bad)
		}
	}
	c.Services = nil
	for _, l := range []Listener{
		{Name: "r", Type: "socks5-remote", Listen: "127.0.0.1:1"},
		{Name: "s", Type: "socks5", Listen: "127.0.0.1:1", Target: struct {
			Peer    string
			Port    uint16
			Service string
		}{Peer: "b", Service: "internet"}},
	} {
		c.Listeners = []Listener{l}
		if c.validate() == nil {
			t.Fatalf("accepted listener %+v", l)
		}
	}
}

func socksFailure(t *testing.T, conn net.Conn, cmd byte, address []byte) byte {
	t.Helper()
	conn.Write([]byte{5, 1, 0})
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0 {
		t.Fatalf("SOCKS negotiation: %v %v", reply, err)
	}
	conn.Write(append([]byte{5, cmd, 0}, address...))
	header := make([]byte, 3)
	if _, err := io.ReadFull(conn, header); err != nil {
		t.Fatal(err)
	}
	return header[1]
}

func domainAddress(host string, port uint16) []byte {
	return binary.BigEndian.AppendUint16(append([]byte{3, byte(len(host))}, host...), port)
}

func TestSocksRemoteThroughExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	socketDir, err := os.MkdirTemp("", "gm-exit-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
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
		c.Control.Socket = filepath.Join(socketDir, name+".sock")
		return c
	}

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
	echoPort := uint16(echo.Addr().(*net.TCPAddr).Port)
	closed, _ := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	closedPort := uint16(closed.Addr().(*net.TCPAddr).Port)
	closed.Close()

	bConfig := makeConfig("b", bKey)
	bConfig.Services = []Service{{Name: "internet", Type: "exit"}, {Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}}}
	bConfig.Inbound = []Rule{{Services: []string{"internet", "echo"}, FromPeers: []string{"a"}}}
	b, err := Start(ctx, bConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	aConfig := makeConfig("a", aKey)
	remote := loopbackAddress(t)
	aConfig.Listeners = []Listener{{Name: "via-b", Type: "socks5-remote", Listen: remote}}
	aConfig.Listeners[0].Target.Peer, aConfig.Listeners[0].Target.Service = "b", "internet"
	a, err := Start(ctx, aConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.host.Peerstore().AddAddrs(bID, b.host.Addrs(), peerstore.TempAddrTTL)
	go a.ServeListeners(ctx)

	// A name resolved on the exit node; the exit reaches its own loopback.
	conn := dialFrontend(t, ctx, remote)
	conn.Write([]byte{5, 1, 0})
	io.ReadFull(conn, make([]byte, 2))
	conn.Write(append([]byte{5, socksConnect, 0}, domainAddress("localhost", echoPort)...))
	header := make([]byte, 3)
	if _, err := io.ReadFull(conn, header); err != nil || header[1] != 0 {
		t.Fatalf("CONNECT via exit: %v %v", header, err)
	}
	if _, _, err := socksAddress(conn); err != nil {
		t.Fatal(err)
	}
	payload := []byte("out through b")
	conn.Write(payload)
	conn.CloseWrite()
	got, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("exit echo: %q %v", got, err)
	}
	conn.Close()

	for _, c := range []struct {
		name    string
		cmd     byte
		address []byte
		want    byte
	}{
		{"refused", socksConnect, binary.BigEndian.AppendUint16([]byte{1, 127, 0, 0, 1}, closedPort), 5},
		{"unresolvable", socksConnect, domainAddress("absent.invalid", 80), 4},
		{"udp", socksAssociate, []byte{1, 0, 0, 0, 0, 0, 0}, 7},
	} {
		conn := dialFrontend(t, ctx, remote)
		if code := socksFailure(t, conn, c.cmd, c.address); code != c.want {
			t.Errorf("%s: SOCKS reply %d, want %d", c.name, code, c.want)
		}
		conn.Close()
	}
	// The exit service needs a destination; a subprocess service takes none.
	for _, req := range []request{{Service: "internet"}, {Service: "echo", Host: "localhost", Port: echoPort}} {
		if _, _, err := a.openSession(ctx, "b", req, "", true); err == nil || err.Error() != noServiceCode {
			t.Errorf("%+v: %v, want %s", req, err, noServiceCode)
		}
	}
}
