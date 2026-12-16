package mesh

import (
	"context"
	"errors"
	"io"
	"log"
	"slices"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"
	ma "github.com/multiformats/go-multiaddr"
)

// How long a fresh outbound node waits for what a daemon has from running
// for a while: connections to the registry's relays (DCUtR and fwd both
// start from one), the hole punching service, which libp2p enables only
// once identify has shown the node a public address, and an observed
// address for each transport its relays connect over (a peer that may
// not use QUIC with this node punches only to its TCP address).
var (
	relayWait = 10 * time.Second
	punchWait = 10 * time.Second
)

// DialServiceNoDaemon is DialService without a daemon: it starts an
// outbound-only node with config in this process, connects in and out to
// the service, and stops the node when the session ends. It fails if
// another gomesh process on this host holds the same identity key.
func DialServiceNoDaemon(ctx context.Context, config Config, alias, service string, in io.Reader, out io.Writer) error {
	n, err := StartOutbound(ctx, config)
	if err != nil {
		return err
	}
	defer n.Close()
	n.prepareOutbound(ctx, alias)
	return n.dialService(ctx, alias, service, in, out)
}

// prepareOutbound gets a fresh outbound node to where a daemon would be
// before it opens its one session: relays connected, then the direct
// attempts (dial, DCUtR, hole punch over fwd) a daemon would have made in
// the background. A session can't move to a better path once open, and
// a borg session lasts long, so it waits for them instead of starting on
// fwd. If all fail, the session opens as policy allows (fwd or nothing).
func (n *Node) prepareOutbound(ctx context.Context, alias string) {
	target, ok := n.registry.Snapshot().Node(alias)
	if !ok {
		return
	}
	id, err := peer.Decode(target.PeerID)
	if err != nil || id == n.host.ID() {
		return
	}
	// A target with public endpoints usually takes a plain dial.
	if len(target.Endpoints) > 0 {
		if conn, _ := n.tryDirect(id); conn != nil {
			return
		}
	}
	n.waitUntil(ctx, relayWait, n.relaysConnected)
	if n.anyRelayConnected() { // DCUtR needs one
		n.waitUntil(ctx, punchWait, func() bool {
			return slices.Contains(n.host.Mux().Protocols(), holepunch.Protocol) && n.observedEachTransport()
		})
	}
	n.upgrades.Do(string(id), func() (any, error) { return nil, n.upgrade(id, false) })
	if n.bestDirect(id) == nil {
		log.Printf("no direct connection to %s; the session takes fwd if cli.policy allows it", alias)
	}
}

// relaysConnected reports whether every relay in the registry (other than
// this node and relays this host has no route to) has a direct connection
// from this node.
func (n *Node) relaysConnected() bool {
	r := n.registry.Snapshot()
	for _, id := range r.Relays() {
		if id == n.host.ID() || n.bestDirect(id) != nil {
			continue
		}
		alias, _ := r.Alias(id)
		node, _ := r.Node(alias)
		if slices.ContainsFunc(endpoints(node), routable) {
			return false
		}
	}
	return true
}

// observedEachTransport reports whether this node has a public address
// for each transport (TCP, QUIC) it holds a direct relay connection over.
func (n *Node) observedEachTransport() bool {
	addrs := n.punchAddrs()
	for _, id := range n.registry.Snapshot().Relays() {
		for _, c := range n.host.Network().ConnsToPeer(id) {
			if c.IsClosed() || !isDirect(c) {
				continue
			}
			for _, code := range []int{ma.P_TCP, ma.P_QUIC_V1} {
				if hasProtocol(c.RemoteMultiaddr(), code) && !slices.ContainsFunc(addrs, func(a string) bool {
					return hasProtocol(ma.StringCast(a), code)
				}) {
					return false
				}
			}
		}
	}
	return true
}

func (n *Node) anyRelayConnected() bool {
	return slices.ContainsFunc(n.registry.Snapshot().Relays(), func(id peer.ID) bool {
		return id != n.host.ID() && n.bestDirect(id) != nil
	})
}

func (n *Node) waitUntil(ctx context.Context, limit time.Duration, ready func() bool) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (n *Node) dialService(ctx context.Context, alias, service string, in io.Reader, out io.Writer) error {
	stream, release, err := n.open(ctx, alias, request{Service: service})
	if err != nil {
		return dialFailure(err)
	}
	defer release()
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { stream.Reset() })
	defer stop()
	go func() {
		if _, err := io.Copy(stream, in); err != nil || stream.CloseWrite() != nil {
			stream.Reset()
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		count, err := stream.Read(buf)
		if count > 0 {
			if _, err := out.Write(buf[:count]); err != nil {
				stream.Reset()
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return &DialError{Code: "RESET"}
		}
	}
}

// dialFailure maps a failed session open to the CLI's codes. Only the
// destination's own verdicts keep their code. Everything else (NO_ROUTE,
// TARGET_NOT_CONNECTED, RELAY_OVERLOADED, ...) means no path was set up
// and maps to PATH_FAILED, with the detail kept.
func dialFailure(err error) *DialError {
	var status sessionError
	if errors.As(err, &status) && (status == deniedCode || status == noServiceCode || status == refusedCode) {
		return &DialError{Code: string(status)}
	}
	return &DialError{Code: "PATH_FAILED", Message: err.Error()}
}
