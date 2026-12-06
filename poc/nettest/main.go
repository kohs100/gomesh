// nettest: underlay reachability / throughput check for TCP and QUIC.
//
//	nettest listen [port]          # prints peer ID and addrs
//	nettest dial <multiaddr/p2p/ID> [MiB]
package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/ping"
	ma "github.com/multiformats/go-multiaddr"
)

const pSink = "/nettest/sink/1"

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: nettest listen [port] | dial <maddr> [MiB]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "listen":
		port := "4001"
		if len(os.Args) > 2 {
			port = os.Args[2]
		}
		h, err := libp2p.New(libp2p.ListenAddrStrings(
			"/ip4/0.0.0.0/tcp/"+port, "/ip4/0.0.0.0/udp/"+port+"/quic-v1"))
		must(err)
		h.SetStreamHandler(pSink, func(s network.Stream) {
			start := time.Now()
			n, err := io.Copy(io.Discard, s)
			el := time.Since(start)
			fmt.Printf("sink %s: %d bytes in %s (%.1f Mbps) err=%v\n", s.Conn().RemoteMultiaddr(), n, el.Round(time.Millisecond), float64(n)*8/el.Seconds()/1e6, err)
			fmt.Fprintf(s, "%d\n", n)
			s.Close()
		})
		fmt.Println("peer:", h.ID())
		for _, a := range h.Addrs() {
			fmt.Println("addr:", a)
		}
		select {}
	case "dial":
		addr, err := ma.NewMultiaddr(os.Args[2])
		must(err)
		ai, err := peer.AddrInfoFromP2pAddr(addr)
		must(err)
		mib := int64(16)
		if len(os.Args) > 3 {
			mib, _ = strconv.ParseInt(os.Args[3], 10, 64)
		}
		h, err := libp2p.New(libp2p.NoListenAddrs)
		must(err)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		start := time.Now()
		must(h.Connect(ctx, *ai))
		c := h.Network().ConnsToPeer(ai.ID)[0]
		fmt.Printf("connected in %s via %s\n", time.Since(start).Round(time.Millisecond), c.RemoteMultiaddr())
		pr := ping.Ping(ctx, h, ai.ID)
		var rtts []time.Duration
		for i := 0; i < 5; i++ {
			r := <-pr
			must(r.Error)
			rtts = append(rtts, r.RTT)
		}
		fmt.Println("ping rtt:", rtts)
		if mib > 0 {
			s, err := h.NewStream(ctx, ai.ID, pSink)
			must(err)
			start = time.Now()
			_, err = io.CopyN(s, rand.Reader, mib<<20)
			must(err)
			must(s.CloseWrite())
			io.ReadAll(s)
			el := time.Since(start)
			fmt.Printf("upload %d MiB in %s (%.1f Mbps)\n", mib, el.Round(time.Millisecond), float64(mib<<20)*8/el.Seconds()/1e6)
		}
	}
}
