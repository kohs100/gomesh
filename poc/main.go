package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	ma "github.com/multiformats/go-multiaddr"
	msmux "github.com/multiformats/go-multistream"
	"golang.org/x/time/rate"
)

const (
	pData   = "/poc/data/0.1"
	pFwd    = "/gomesh/fwd/0.1"    // client -> relay: "forward me to <peer>"
	pFwdIn  = "/gomesh/fwd-in/0.1" // relay -> target: "<src peer> wants you"
	noiseID = "/noise"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func mkRelay(limit *relay.RelayLimit) host.Host {
	res := relay.DefaultResources()
	res.Limit = limit
	h, err := libp2p.New(
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
		libp2p.EnableRelayService(relay.WithResources(res)),
		libp2p.ForceReachabilityPublic(),
	)
	must(err)
	return h
}

func mkNode() host.Host {
	h, err := libp2p.New(
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
		libp2p.EnableRelay(),
		libp2p.ForceReachabilityPrivate(),
	)
	must(err)
	return h
}

func circuit(r host.Host, target peer.ID) ma.Multiaddr {
	return ma.StringCast(fmt.Sprintf("%s/p2p/%s/p2p-circuit/p2p/%s", r.Addrs()[0], r.ID(), target))
}

func describe(c network.Conn) string {
	return fmt.Sprintf("%s limited=%v", c.RemoteMultiaddr(), c.Stat().Limited)
}

// sink handler: counts bytes until EOF / reset
func sinkHandler(s network.Stream) {
	n, err := io.Copy(io.Discard, s)
	fmt.Printf("    [B] sink got %d bytes (err=%v) via %s\n", n, err, describe(s.Conn()))
	s.Close()
}

func send(ctx context.Context, s network.Stream, n int64) error {
	_, err := io.CopyN(s, rand.Reader, n)
	if err != nil {
		s.Reset()
		return err
	}
	return s.CloseWrite()
}

// ---- app-level forwarding ----

type streamConn struct{ network.Stream }

func (c streamConn) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (c streamConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

func readLine(r *bufio.Reader) string {
	l, err := r.ReadString('\n')
	must(err)
	return l[:len(l)-1]
}

type rlWriter struct {
	w   io.Writer
	lim *rate.Limiter
	ctx context.Context
}

func (r rlWriter) Write(p []byte) (int, error) {
	for off := 0; off < len(p); {
		n := min(len(p)-off, r.lim.Burst())
		if err := r.lim.WaitN(r.ctx, n); err != nil {
			return off, err
		}
		w, err := r.w.Write(p[off : off+n])
		off += w
		if err != nil {
			return off, err
		}
	}
	return len(p), nil
}

// relay side: splice client stream to target with a per-relay bandwidth limit (local config)
func fwdRelayHandler(h host.Host, bytesPerSec int) network.StreamHandler {
	return func(s network.Stream) {
		br := bufio.NewReader(s)
		target, err := peer.Decode(readLine(br))
		must(err)
		// only to peers we already hold a conn to (reservation holders); never dial out
		ctx := network.WithNoDial(context.Background(), "fwd")
		t, err := h.NewStream(ctx, target, pFwdIn)
		if err != nil {
			fmt.Println("    [R] fwd target unreachable:", err)
			s.Reset()
			return
		}
		fmt.Fprintf(t, "%s\n", s.Conn().RemotePeer())
		lim := rate.NewLimiter(rate.Limit(bytesPerSec), 64*1024)
		bg := context.Background()
		go func() { io.Copy(rlWriter{t, lim, bg}, br); t.CloseWrite() }()
		io.Copy(rlWriter{s, lim, bg}, t)
		s.CloseWrite()
	}
}

func fwdTargetHandler(h host.Host) network.StreamHandler {
	return func(s network.Stream) {
		br := bufio.NewReader(s)
		src, err := peer.Decode(readLine(br))
		must(err)
		tr, err := noise.New(noiseID, h.Peerstore().PrivKey(h.ID()), nil)
		must(err)
		// NOTE: br may have buffered past the header; header is sent alone before noise, fine for PoC
		sc, err := tr.SecureInbound(context.Background(), streamConn{s}, src)
		if err != nil {
			fmt.Println("    [B] e2e noise failed:", err)
			s.Reset()
			return
		}
		start := time.Now()
		n, _ := io.Copy(io.Discard, sc)
		fmt.Printf("    [B] fwd e2e from %s (authenticated=%v): %d bytes in %s via relay %s\n",
			sc.RemotePeer().ShortString(), sc.RemotePeer() == src, n, time.Since(start).Round(time.Millisecond), s.Conn().RemotePeer().ShortString())
		sc.Close()
	}
}

func main() {
	ctx := context.Background()
	r1 := mkRelay(relay.DefaultLimit()) // "metered": stock circuit v2 limits
	r2 := mkRelay(nil)                  // "unmetered": no circuit limits
	a, b := mkNode(), mkNode()
	b.SetStreamHandler(pData, sinkHandler)
	b.SetStreamHandler(pFwdIn, fwdTargetHandler(b))
	r1.SetStreamHandler(pFwd, fwdRelayHandler(r1, 4<<20))
	r2.SetStreamHandler(pFwd, fwdRelayHandler(r2, 4<<20))

	for _, r := range []host.Host{r1, r2} {
		ai := peer.AddrInfo{ID: r.ID(), Addrs: r.Addrs()}
		must(b.Connect(ctx, ai))
		_, err := client.Reserve(ctx, b, ai)
		must(err)
		must(a.Connect(ctx, ai))
	}
	fmt.Println("B reserved on R1, R2")

	fmt.Println("\n[T1] A dials B via R1 circuit, then asks for R2 circuit")
	must(a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: []ma.Multiaddr{circuit(r1, b.ID())}}))
	a.Peerstore().ClearAddrs(b.ID())
	err := a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: []ma.Multiaddr{circuit(r2, b.ID())}})
	fmt.Println("  Connect(R2 addr) err:", err)
	for _, c := range a.Network().ConnsToPeer(b.ID()) {
		fmt.Println("  conn:", describe(c))
	}
	c2, err := a.Network().DialPeer(ctx, b.ID())
	fmt.Println("  DialPeer ->", describe(c2), err)

	fmt.Println("\n[T2] 1 MiB over R1 (stock limit) circuit")
	s, err := a.NewStream(network.WithAllowLimitedConn(ctx, "t2"), b.ID(), pData)
	must(err)
	fmt.Println("  send err:", send(ctx, s, 1<<20))
	time.Sleep(300 * time.Millisecond)

	fmt.Println("\n[T3] force direct dial while relayed conn exists; then pick conn per stream")
	time.Sleep(200 * time.Millisecond)
	a.Peerstore().ClearAddrs(b.ID())
	must(a.Connect(ctx, peer.AddrInfo{ID: b.ID(), Addrs: []ma.Multiaddr{circuit(r2, b.ID())}}))
	fmt.Println("  re-dialed via R2 (unlimited):", describe(a.Network().ConnsToPeer(b.ID())[0]))
	a.Peerstore().AddAddrs(b.ID(), b.Addrs(), time.Hour)
	dc, err := a.Network().DialPeer(network.WithForceDirectDial(ctx, "t3"), b.ID())
	must(err)
	fmt.Println("  forced direct ->", describe(dc))
	for _, c := range a.Network().ConnsToPeer(b.ID()) {
		fmt.Println("  conn:", describe(c))
	}
	// proper way: multistream negotiation on a specific conn
	for _, c := range a.Network().ConnsToPeer(b.ID()) {
		cs, err := c.NewStream(network.WithAllowLimitedConn(ctx, "t3"))
		must(err)
		must(selectProto(cs, pData))
		fmt.Println("  chosen-conn stream on", describe(c), "send err:", send(ctx, cs, 4<<20))
	}
	time.Sleep(300 * time.Millisecond)
	a.Network().ClosePeer(b.ID())
	time.Sleep(200 * time.Millisecond)

	fmt.Println("\n[T4] app-level forwarding via chosen relay (A has NO conn to B)")
	fmt.Println("  conns A->B:", len(a.Network().ConnsToPeer(b.ID())))
	for _, r := range []host.Host{r1, r2} {
		fs, err := a.NewStream(ctx, r.ID(), pFwd)
		must(err)
		fmt.Fprintf(fs, "%s\n", b.ID())
		tr, err := noise.New(noiseID, a.Peerstore().PrivKey(a.ID()), nil)
		must(err)
		sc, err := tr.SecureOutbound(ctx, streamConn{fs}, b.ID())
		must(err)
		start := time.Now()
		_, err = io.CopyN(sc, rand.Reader, 8<<20)
		must(err)
		fs.CloseWrite()
		io.Copy(io.Discard, fs)
		fmt.Printf("  via %s: sent 8 MiB in %s (limit 4 MiB/s)\n", r.ID().ShortString(), time.Since(start).Round(time.Millisecond))
	}
	time.Sleep(300 * time.Millisecond)
	fmt.Println("  conns A->B after fwd:", len(a.Network().ConnsToPeer(b.ID())))
	os.Exit(0)
}

func selectProto(s network.Stream, p string) error {
	if err := msmux.SelectProtoOrFail(p, s); err != nil {
		return err
	}
	return s.SetProtocol(protocol.ID(p))
}
