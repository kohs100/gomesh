// hptest: DCUtR hole punching success-rate test.
//
//	hptest relay [port]                                   # public relay node
//	hptest target <port> <relay-maddr/p2p/ID>...         # node behind NAT; one addr per relay pins its transport
//	hptest client <relay-maddr/p2p/ID> <targetID> tcp|quic [trials] [MiB]
//
// client: per trial, dial target via relay circuit, wait for a direct conn,
// report transport and time, optionally push MiB over the direct conn.
package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/host/observedaddrs"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"
	"github.com/libp2p/go-libp2p/p2p/protocol/ping"
	quic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
	msmux "github.com/multiformats/go-multistream"
)

const pSink = "/hptest/sink/1"

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func ts() string { return time.Now().Format("15:04:05.000") }

func sink(s network.Stream) {
	start := time.Now()
	n, err := io.Copy(io.Discard, s)
	el := time.Since(start)
	fmt.Printf("%s sink %d bytes in %s (%.1f Mbps) via %s err=%v\n", ts(), n, el.Round(time.Millisecond), float64(n)*8/el.Seconds()/1e6, s.Conn().RemoteMultiaddr(), err)
	fmt.Fprintf(s, "%d\n", n)
	s.Close()
}

type notifee struct{}

func (notifee) Listen(network.Network, ma.Multiaddr)      {}
func (notifee) ListenClose(network.Network, ma.Multiaddr) {}
func (notifee) Connected(_ network.Network, c network.Conn) {
	fmt.Printf("%s + conn %s %s %s limited=%v\n", ts(), c.RemotePeer().ShortString(), c.Stat().Direction, c.RemoteMultiaddr(), c.Stat().Limited)
}
func (notifee) Disconnected(_ network.Network, c network.Conn) {
	fmt.Printf("%s - conn %s %s\n", ts(), c.RemotePeer().ShortString(), c.RemoteMultiaddr())
}

// relayInfo accepts comma-separated maddrs of the same relay peer.
func relayInfo(s string) peer.AddrInfo {
	var out peer.AddrInfo
	for _, part := range strings.Split(s, ",") {
		ai, err := peer.AddrInfoFromString(part)
		must(err)
		out.ID = ai.ID
		out.Addrs = append(out.Addrs, ai.Addrs...)
	}
	return out
}

func keepReservation(ctx context.Context, h host.Host, r peer.AddrInfo) {
	for {
		if err := h.Connect(ctx, r); err != nil {
			fmt.Println(ts(), "relay connect failed:", err)
			time.Sleep(5 * time.Second)
			continue
		}
		rsv, err := client.Reserve(ctx, h, r)
		if err != nil {
			fmt.Println(ts(), "reserve failed:", err)
			time.Sleep(5 * time.Second)
			continue
		}
		fmt.Println(ts(), "reserved until", rsv.Expiration.Format("15:04:05"))
		time.Sleep(time.Until(rsv.Expiration) / 2)
	}
}

func printAddrsLater(h host.Host) {
	time.Sleep(5 * time.Second)
	for _, c := range h.Network().Conns() {
		fmt.Println("conn:", c.RemotePeer().ShortString(), c.RemoteMultiaddr(), "local", c.LocalMultiaddr())
	}
	last := ""
	for {
		cur := ""
		for _, a := range h.Addrs() {
			if manet.IsPublicAddr(a) {
				cur += " " + a.String()
			}
		}
		if cur != last {
			fmt.Println(ts(), "public addrs:", cur)
			last = cur
		}
		time.Sleep(2 * time.Second)
	}
}

func main() {
	observedaddrs.ActivationThresh = 1 // tiny mesh: a single observer (the relay) must be enough
	if len(os.Args) < 2 {
		fmt.Println("usage: see source")
		os.Exit(2)
	}
	ctx := context.Background()
	switch os.Args[1] {
	case "relay":
		port := arg(2, "4001")
		h, err := libp2p.New(
			libp2p.ListenAddrStrings("/ip4/0.0.0.0/tcp/"+port, "/ip4/0.0.0.0/udp/"+port+"/quic-v1"),
			libp2p.EnableRelayService(), // stock limits: signaling only
			libp2p.ForceReachabilityPublic(),
		)
		must(err)
		h.Network().Notify(notifee{})
		fmt.Println("peer:", h.ID())
		select {}

	case "target":
		// target <port> <relay-maddr> [<relay-maddr> ...]
		// Each relay is given a single address, which pins the transport used to reach it.
		port := os.Args[2]
		h, err := libp2p.New(
			libp2p.ListenAddrStrings("/ip4/0.0.0.0/tcp/"+port, "/ip4/0.0.0.0/udp/"+port+"/quic-v1"),
			libp2p.EnableRelay(),
			libp2p.EnableHolePunching(hpOpts()...),
			libp2p.ForceReachabilityPrivate(),
		)
		must(err)
		h.Network().Notify(notifee{})
		h.SetStreamHandler(pSink, sink)
		fmt.Println("peer:", h.ID())
		for _, rs := range os.Args[3:] {
			go keepReservation(ctx, h, relayInfo(rs))
		}
		go printAddrsLater(h)
		select {}

	case "client":
		// client <relay-maddr> <targetID> tcp|quic [trials] [MiB]
		// A fresh host (fresh ports) per trial so trials are independent.
		// Bulk over QUIC is refused unless HP_ALLOW_QUIC_BULK=1 (outside-only paths).
		r := relayInfo(os.Args[2])
		target, err := peer.Decode(os.Args[3])
		must(err)
		mode := os.Args[4]
		trials, _ := strconv.Atoi(arg(5, "5"))
		mib, _ := strconv.ParseInt(arg(6, "0"), 10, 64)
		if mode == "quic" && mib > 0 && os.Getenv("HP_ALLOW_QUIC_BULK") != "1" {
			fmt.Println("refusing: no bulk transfer over QUIC across the institutional boundary")
			os.Exit(2)
		}
		ok := 0
		var times []time.Duration
		for i := 1; i <= trials; i++ {
			fmt.Printf("\n=== trial %d/%d (%s)\n", i, trials, mode)
			if d, good := clientTrial(ctx, r, target, mode, mib); good {
				ok++
				times = append(times, d)
			}
		}
		fmt.Printf("\nSUMMARY %s: %d/%d direct, times=%v\n", mode, ok, trials, times)
	}
}

func clientTrial(ctx context.Context, r peer.AddrInfo, target peer.ID, mode string, mib int64) (time.Duration, bool) {
	var opts []libp2p.Option
	switch mode {
	case "tcp":
		opts = append(opts, libp2p.Transport(tcp.NewTCPTransport), libp2p.ListenAddrStrings("/ip4/0.0.0.0/tcp/0"))
	case "quic":
		opts = append(opts, libp2p.Transport(quic.NewTransport), libp2p.ListenAddrStrings("/ip4/0.0.0.0/udp/0/quic-v1"))
	default:
		must(fmt.Errorf("mode must be tcp|quic"))
	}
	opts = append(opts, libp2p.EnableRelay(), libp2p.EnableHolePunching(hpOpts()...), libp2p.ForceReachabilityPrivate())
	h, err := libp2p.New(opts...)
	must(err)
	defer h.Close()
	if err := h.Connect(ctx, r); err != nil {
		fmt.Println("relay connect failed:", err)
		return 0, false
	}
	time.Sleep(2 * time.Second) // let identify settle (observed addrs)
	circ := ma.StringCast(fmt.Sprintf("/p2p/%s/p2p-circuit", r.ID))
	start := time.Now()
	if err := h.Connect(network.WithAllowLimitedConn(ctx, "hp"), peer.AddrInfo{ID: target, Addrs: []ma.Multiaddr{circ}}); err != nil {
		fmt.Println("relayed connect failed:", err)
		return 0, false
	}
	var direct network.Conn
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline) && direct == nil; time.Sleep(100 * time.Millisecond) {
		for _, c := range h.Network().ConnsToPeer(target) {
			if !c.Stat().Limited && !isProxy(c) {
				direct = c
			}
		}
	}
	if direct == nil {
		fmt.Println("RESULT FAIL (no direct conn in 30s)")
		return 0, false
	}
	el := time.Since(start)
	fmt.Printf("RESULT OK in %s via %s (%s)\n", el.Round(time.Millisecond), direct.RemoteMultiaddr(), direct.Stat().Direction)
	pr := ping.Ping(ctx, h, target)
	var rtts []time.Duration
	for j := 0; j < 3; j++ {
		if p := <-pr; p.Error == nil {
			rtts = append(rtts, p.RTT.Round(100*time.Microsecond))
		}
	}
	fmt.Println("ping:", rtts)
	if mib > 0 {
		s, err := direct.NewStream(ctx)
		must(err)
		must(selectProto(s, pSink))
		st := time.Now()
		_, err = io.CopyN(s, rand.Reader, mib<<20)
		must(err)
		s.CloseWrite()
		io.ReadAll(s)
		d := time.Since(st)
		fmt.Printf("upload %d MiB in %s (%.1f Mbps)\n", mib, d.Round(time.Millisecond), float64(mib<<20)*8/d.Seconds()/1e6)
	}
	return el.Round(time.Millisecond), true
}

func arg(i int, def string) string {
	if len(os.Args) > i {
		return os.Args[i]
	}
	return def
}

func isProxy(c network.Conn) bool {
	_, err := c.RemoteMultiaddr().ValueForProtocol(ma.P_CIRCUIT)
	return err == nil
}

func selectProto(s network.Stream, p string) error {
	if err := msmux.SelectProtoOrFail(p, s); err != nil {
		return err
	}
	return s.SetProtocol(protocol.ID(p))
}

// HP_DDT=<duration> sets holepunch.DirectDialTimeout (preflight direct dial + each punch attempt).
func hpOpts() []holepunch.Option {
	if v := os.Getenv("HP_DDT"); v != "" {
		d, err := time.ParseDuration(v)
		must(err)
		fmt.Println("holepunch DirectDialTimeout =", d)
		return []holepunch.Option{holepunch.DirectDialTimeout(d)}
	}
	return nil
}
