package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gomesh/internal/identity"

	"github.com/libp2p/go-libp2p/core/peerstore"
)

func TestDirectSessionsAndControl(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	socketDir, err := os.MkdirTemp("", "gm-test-")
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
	data := fmt.Sprintf(`version: 1
revision: 1
network: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}
nodes:
  a: {peer_id: %s, ipv6: 'fd00::10'}
  b: {peer_id: %s, ipv6: 'fd00::2'}
`, aID, bID)
	if err := os.WriteFile(source, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	makeConfig := func(name, key string) Config {
		var c Config
		c.Node.PrivateKey = key
		c.Registry.Source, c.Registry.Cache = source, filepath.Join(dir, name+".cache")
		c.Control.Socket = filepath.Join(socketDir, name+".sock")
		return c
	}

	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.AcceptTCP()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(5 * time.Second))
				data, err := io.ReadAll(conn)
				if err == nil {
					conn.Write(data)
				}
			}()
		}
	}()
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			count, sender, err := udp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			udp.WriteToUDP(buf[:count], sender)
		}
	}()
	udpPort := uint16(udp.LocalAddr().(*net.UDPAddr).Port)
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	bConfig := makeConfig("b", bKey)
	bConfig.Inbound = []Rule{
		{Services: []string{"echo", "absent", "metrics"}, FromPeers: []string{"a"}},
		{Proto: protocols{"tcp"}, Ports: []string{fmt.Sprint(port)}, FromPeers: []string{"a"}},
		{Proto: protocols{"udp"}, Ports: []string{fmt.Sprint(udpPort)}, FromPeers: []string{"a"}},
	}
	bConfig.Services = []Service{{Name: "echo", Type: "subprocess", Command: []string{"/bin/cat"}}}
	b, err := Start(ctx, bConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	aConfig := makeConfig("a", aKey)
	socks, tcp, dns := loopbackAddress(t), loopbackAddress(t), loopbackAddress(t)
	creds := filepath.Join(dir, "users")
	if err := os.WriteFile(creds, []byte("user:secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	aConfig.Listeners = []Listener{
		{Name: "socks", Type: "socks5", Listen: socks},
		{Name: "tcp", Type: "tcp", Listen: tcp},
		{Name: "dns", Type: "dns", Listen: dns},
	}
	aConfig.Listeners[0].Auth.Type, aConfig.Listeners[0].Auth.CredentialsFile = "userpass", creds
	aConfig.Listeners[1].Target.Peer, aConfig.Listeners[1].Target.Port = "b", port
	a, err := Start(ctx, aConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.host.Peerstore().AddAddrs(bID, b.host.Addrs(), peerstore.TempAddrTTL)
	payload := []byte("binary\x00payload\n")
	stream, release, err := a.open(ctx, "b", request{Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer stream.Close()
	if err := stream.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := stream.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(stream)
	if err != nil || !bytes.Equal(reply, payload) {
		t.Fatalf("TCP echo: %q, %v", reply, err)
	}

	controlCtx, stop := context.WithCancel(ctx)
	server := make(chan error, 1)
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: aConfig.Control.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	go func() { server <- a.serveControl(controlCtx, os.Getgid()) }()
	defer func() {
		stop()
		if err := <-server; err != nil {
			t.Error(err)
		}
	}()
	for {
		info, err := os.Stat(aConfig.Control.Socket)
		if err == nil && info.Mode().Perm() == 0660 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("control socket did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}

	var stdout bytes.Buffer
	if err := DialService(ctx, aConfig.Control.Socket, "b", "echo", bytes.NewReader(payload), &stdout); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stdout.Bytes(), payload) {
		t.Fatalf("CLI echo: %q", stdout.Bytes())
	}
	for service, code := range map[string]string{"blocked": deniedCode, "absent": noServiceCode} {
		err := DialService(ctx, aConfig.Control.Socket, "b", service, bytes.NewReader(nil), io.Discard)
		var dial *DialError
		if !errors.As(err, &dial) || dial.Code != code {
			t.Fatalf("%s: got %v, want %s", service, err, code)
		}
	}
	stdout.Reset()
	if err := ReadStatus(ctx, aConfig.Control.Socket, "--all", true, false, &stdout); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), `"a": {`) || !strings.Contains(stdout.String(), `"b": {`) ||
		strings.Contains(stdout.String(), `"host"`) || !strings.Contains(stdout.String(), `"version"`) {
		t.Fatalf("unexpected mesh status: %s", stdout.String())
	}
	// b's rule lets a read its metrics; a answers its own from the control socket.
	stdout.Reset()
	if err := ReadStatus(ctx, aConfig.Control.Socket, "b", false, true, &stdout); err != nil {
		t.Fatal(err)
	}
	var metrics reportResult[nodeMetrics]
	if err := json.Unmarshal(stdout.Bytes(), &metrics); err != nil {
		t.Fatal(err)
	}
	if m := metrics.Nodes["b"]; m.Services["echo"].State == "" || (runtime.GOOS == "linux" && (m.Host == nil || m.Host.Memory.Total == 0)) {
		t.Fatalf("unexpected metrics: %s", stdout.String())
	}
	stdout.Reset()
	if err := ReadRegistry(ctx, aConfig.Control.Socket, false, &stdout); err != nil {
		t.Fatal(err)
	}
	if text := stdout.String(); !strings.HasPrefix(text, "# registry revision 1, as used by a\n") ||
		!strings.Contains(text, "\nrevision: 1\n") || strings.Contains(text, "failed:") {
		t.Fatalf("unexpected registry: %s", text)
	}

	frontendCtx, stopListeners := context.WithCancel(ctx)
	frontends := make(chan error, 1)
	go func() { frontends <- a.ServeListeners(frontendCtx) }()
	defer func() {
		stopListeners()
		if err := <-frontends; err != nil {
			t.Error(err)
		}
	}()
	testTCPFrontend(t, ctx, tcp, "", port, payload)
	testTCPFrontend(t, ctx, socks, "b.mesh", port, payload)
	testUDPFrontend(t, ctx, socks, udpPort, payload)
	testDNSFrontend(t, dns)
	active, unregister, err := a.open(ctx, "b", request{Service: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	defer active.Reset()
	if err := active.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(data, "revision: 1", "revision: 2", 1)
	updated = strings.Replace(updated, fmt.Sprintf("  a: {peer_id: %s, ipv6: 'fd00::10'}\n", aID), "", 1)
	if err := os.WriteFile(source, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	var buf [1]byte
	if _, err := active.Read(buf[:]); err == nil || errors.Is(err, io.EOF) || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected a reset after revoke, got %v", err)
	}

}
