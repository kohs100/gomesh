// fwdtest: application-level relay (/gomesh/fwd) over a real relay, with
// end-to-end Noise and relay-side token-bucket shaping.
//
//	fwdtest relay <port> <Mbps|0> [peer-relay-maddr ...]   # 0 = unlimited (per session, per direction)
//	fwdtest target <relay-maddr/p2p/ID>
//	FWD_HOPS=<relayID,...> fwdtest client <relay-maddr/p2p/ID> <targetID> <MiB> [sessions]
//
// Header framing is exact-length (uvarint length + bytes), never buffered past.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"golang.org/x/time/rate"
)

const (
	pFwd   = "/gomesh/fwd/1"
	pFwdIn = "/gomesh/fwd-in/1"
)

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func ts() string { return time.Now().Format("15:04:05.000") }

// ---- exact-length header framing ----

type byteReader struct{ io.Reader }

func (b byteReader) ReadByte() (byte, error) {
	var p [1]byte
	_, err := io.ReadFull(b.Reader, p[:])
	return p[0], err
}

func writeMsg(w io.Writer, b []byte) error {
	var l [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(l[:], uint64(len(b)))
	_, err := w.Write(append(l[:n], b...))
	return err
}

func readMsg(r io.Reader) ([]byte, error) {
	n, err := binary.ReadUvarint(byteReader{r})
	if err != nil {
		return nil, err
	}
	if n > 1024 {
		return nil, fmt.Errorf("header too large")
	}
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return b, err
}

// ---- stream as net.Conn for noise ----

type streamConn struct{ network.Stream }

func (streamConn) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (streamConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

// ---- shaping ----

type rlWriter struct {
	w   io.Writer
	lim *rate.Limiter
}

func (r rlWriter) Write(p []byte) (int, error) {
	if r.lim == nil {
		return r.w.Write(p)
	}
	for off := 0; off < len(p); {
		n := min(len(p)-off, r.lim.Burst())
		if err := r.lim.WaitN(context.Background(), n); err != nil {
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

func newLimiter(mbps float64) *rate.Limiter {
	if mbps <= 0 {
		return nil
	}
	return rate.NewLimiter(rate.Limit(mbps*1e6/8), 32*1024)
}

func main() {
	ctx := context.Background()
	switch os.Args[1] {
	case "relay":
		// relay <port> <Mbps|0> [peer-relay-maddr ...]
		// Peer relays are kept connected; the address given pins the transport.
		port := os.Args[2]
		mbps, _ := strconv.ParseFloat(os.Args[3], 64)
		h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/0.0.0.0/tcp/"+port, "/ip4/0.0.0.0/udp/"+port+"/quic-v1"),
			libp2p.ForceReachabilityPublic(), identity())
		must(err)
		relays := map[peer.ID]bool{}
		for _, a := range os.Args[4:] {
			ai, err := peer.AddrInfoFromString(a)
			must(err)
			relays[ai.ID] = true
			go func(ai peer.AddrInfo) {
				for {
					if len(h.Network().ConnsToPeer(ai.ID)) == 0 {
						if err := h.Connect(ctx, ai); err != nil {
							fmt.Println(ts(), "peer relay connect failed:", err)
						} else {
							fmt.Println(ts(), "peer relay connected:", ai.ID.ShortString(), h.Network().ConnsToPeer(ai.ID)[0].RemoteMultiaddr())
						}
					}
					time.Sleep(5 * time.Second)
				}
			}(*ai)
		}
		h.SetStreamHandler(pFwd, func(s network.Stream) {
			hd, err := readHeader(s)
			if err != nil {
				s.Reset()
				return
			}
			from := s.Conn().RemotePeer()
			if !relays[from] || hd.src == "" {
				hd.src = from // first relay: trust only the authenticated remote peer
			}
			var t network.Stream
			if len(hd.hops) > 0 {
				next := hd.hops[0]
				if !relays[next] {
					fmt.Println(ts(), "fwd: next hop is not a known relay")
					s.Reset()
					return
				}
				t, err = h.NewStream(ctx, next, pFwd)
				if err == nil {
					err = writeHeader(t, header{target: hd.target, src: hd.src, hops: hd.hops[1:]})
				}
			} else {
				// only to peers we already hold a conn with; never dial out
				t, err = h.NewStream(network.WithNoDial(ctx, "fwd"), hd.target, pFwdIn)
				if err == nil {
					err = writeMsg(t, []byte(hd.src))
				}
			}
			if err != nil {
				fmt.Println(ts(), "fwd: next unreachable:", err)
				s.Reset()
				return
			}
			start := time.Now()
			done := make(chan int64, 1)
			go func() {
				n, _ := io.Copy(rlWriter{t, newLimiter(mbps)}, s)
				t.CloseWrite()
				done <- n
			}()
			m, _ := io.Copy(rlWriter{s, newLimiter(mbps)}, t)
			s.CloseWrite()
			n := <-done
			fmt.Printf("%s fwd src=%s in=%s out=%s(%s): up %d down %d bytes in %s\n", ts(), hd.src.ShortString(),
				s.Conn().RemoteMultiaddr(), t.Conn().RemotePeer().ShortString(), t.Conn().RemoteMultiaddr(), n, m, time.Since(start).Round(time.Millisecond))
			s.Close()
			t.Close()
		})
		fmt.Println("peer:", h.ID(), "limit Mbps:", mbps)
		select {}

	case "target":
		r, err := peer.AddrInfoFromString(os.Args[2])
		must(err)
		h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/0.0.0.0/tcp/0"))
		must(err)
		tr, err := noise.New(noise.ID, h.Peerstore().PrivKey(h.ID()), nil)
		must(err)
		h.SetStreamHandler(pFwdIn, func(s network.Stream) {
			hdr, err := readMsg(s)
			if err != nil {
				s.Reset()
				return
			}
			src, err := peer.IDFromBytes(hdr)
			if err != nil {
				s.Reset()
				return
			}
			sc, err := tr.SecureInbound(ctx, streamConn{s}, src)
			if err != nil {
				fmt.Println(ts(), "e2e noise failed:", err)
				s.Reset()
				return
			}
			n, _ := io.Copy(io.Discard, sc)
			fmt.Fprintf(sc, "%d\n", n)
			sc.Close()
		})
		fmt.Println("peer:", h.ID())
		for {
			if err := h.Connect(ctx, *r); err != nil {
				fmt.Println(ts(), "relay connect failed:", err)
			}
			time.Sleep(10 * time.Second)
		}

	case "client":
		r, err := peer.AddrInfoFromString(os.Args[2])
		must(err)
		target, err := peer.Decode(os.Args[3])
		must(err)
		mib, _ := strconv.ParseInt(os.Args[4], 10, 64)
		sessions := 1
		if len(os.Args) > 5 {
			sessions, _ = strconv.Atoi(os.Args[5])
		}
		var hops []peer.ID
		if v := os.Getenv("FWD_HOPS"); v != "" {
			for _, f := range strings.Split(v, ",") {
				id, err := peer.Decode(f)
				must(err)
				hops = append(hops, id)
			}
		}
		h, err := libp2p.New(libp2p.NoListenAddrs)
		must(err)
		cctx, cancel := context.WithTimeout(ctx, 120*time.Second) // never hang forever
		defer cancel()
		ctx := cctx
		must(h.Connect(ctx, *r))
		fmt.Println("first hop:", h.Network().ConnsToPeer(r.ID)[0].RemoteMultiaddr(), "extra hops:", len(hops))
		tr, err := noise.New(noise.ID, h.Peerstore().PrivKey(h.ID()), nil)
		must(err)
		var setups []time.Duration
		for i := 0; i < sessions; i++ {
			st := time.Now()
			fs, err := h.NewStream(ctx, r.ID, pFwd)
			must(err)
			must(writeHeader(fs, header{target: target, hops: hops}))
			sc, err := tr.SecureOutbound(ctx, streamConn{fs}, target)
			must(err)
			setup := time.Since(st)
			setups = append(setups, setup)
			t0 := time.Now()
			if mib > 0 {
				_, err = io.CopyN(sc, rand.Reader, mib<<20)
				must(err)
			}
			fs.CloseWrite()
			line, err := bufio.NewReader(sc).ReadString('\n')
			must(err)
			el := time.Since(t0)
			if mib > 0 {
				fmt.Printf("session %d: setup %s, %d MiB in %s (%.1f Mbps), target got %s", i, setup.Round(time.Millisecond), mib, el.Round(time.Millisecond), float64(mib<<20)*8/el.Seconds()/1e6, line)
			}
			sc.Close()
		}
		sort.Slice(setups, func(i, j int) bool { return setups[i] < setups[j] })
		fmt.Printf("setup latency over %d sessions: min %s median %s max %s (relay ping below)\n", sessions,
			setups[0].Round(time.Millisecond), setups[len(setups)/2].Round(time.Millisecond), setups[len(setups)-1].Round(time.Millisecond))
		_ = host.Host(h)
	}
}

// header = msg(target) msg(src, may be empty) msg(nhops) msg(hop)...
type header struct {
	target peer.ID
	src    peer.ID
	hops   []peer.ID
}

func writeHeader(w io.Writer, h header) error {
	msgs := [][]byte{[]byte(h.target), []byte(h.src), {byte(len(h.hops))}}
	for _, x := range h.hops {
		msgs = append(msgs, []byte(x))
	}
	for _, m := range msgs {
		if err := writeMsg(w, m); err != nil {
			return err
		}
	}
	return nil
}

func readHeader(r io.Reader) (header, error) {
	var h header
	b, err := readMsg(r)
	if err != nil {
		return h, err
	}
	if h.target, err = peer.IDFromBytes(b); err != nil {
		return h, err
	}
	if b, err = readMsg(r); err != nil {
		return h, err
	}
	if len(b) > 0 {
		if h.src, err = peer.IDFromBytes(b); err != nil {
			return h, err
		}
	}
	if b, err = readMsg(r); err != nil || len(b) != 1 {
		return h, fmt.Errorf("bad hop count")
	}
	if b[0] > 2 {
		return h, fmt.Errorf("too many hops")
	}
	for i := 0; i < int(b[0]); i++ {
		hb, err := readMsg(r)
		if err != nil {
			return h, err
		}
		id, err := peer.IDFromBytes(hb)
		if err != nil {
			return h, err
		}
		h.hops = append(h.hops, id)
	}
	return h, nil
}

// identity loads/creates a persistent key when FWD_KEY is set (stable peer IDs across restarts).
func identity() libp2p.Option {
	path := os.Getenv("FWD_KEY")
	if path == "" {
		return libp2p.RandomIdentity
	}
	if b, err := os.ReadFile(path); err == nil {
		k, err := crypto.UnmarshalPrivateKey(b)
		must(err)
		return libp2p.Identity(k)
	}
	k, _, err := crypto.GenerateEd25519Key(rand.Reader)
	must(err)
	b, err := crypto.MarshalPrivateKey(k)
	must(err)
	must(os.WriteFile(path, b, 0o600))
	return libp2p.Identity(k)
}
