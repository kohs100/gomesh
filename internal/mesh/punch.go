package mesh

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// Hole punching signaled through a forwarding path. DCUtR needs a circuit
// connection, so both ends must reach one common relay; this works for any
// pair that has a forwarding path. The exchange mirrors DCUtR, inside the
// end-to-end channel:
//
//	A → B  connect {A's public addresses}     (A starts a timer)
//	B → A  connect {B's public addresses}     (A: rtt = elapsed)
//	A → B  sync                               B dials A at once,
//	                                          A dials B after rtt/2
//
// Both dial with simultaneous-connect roles (A server, B client, as in
// DCUtR) so a TCP simultaneous open settles which side runs the security
// handshake as initiator. Each side's underlay rules still filter what it
// dials and accepts.
const (
	punchProtocol = "/gomesh/punch/1" // a session kind; only inside a forwarded channel
	punchAttempts = 2
	punchMaxAddrs = 16
	punchParallel = 4
)

// punchAddrAllowed filters exchanged addresses; tests widen it to loopback.
var punchAddrAllowed = manet.IsPublicAddr

type punchMessage struct {
	Type  string   `json:"type"` // connect | sync
	Addrs []string `json:"addrs,omitempty"`
}

// punchAddrs are this node's public, non-relayed addresses: listen
// addresses and the ones peers observed.
func (n *Node) punchAddrs() []string {
	var addrs []string
	for _, a := range n.host.Addrs() {
		if !hasProtocol(a, ma.P_CIRCUIT) && punchAddrAllowed(a) && len(addrs) < punchMaxAddrs {
			addrs = append(addrs, a.String())
		}
	}
	return addrs
}

func parsePunchAddrs(values []string) []ma.Multiaddr {
	var addrs []ma.Multiaddr
	for _, value := range values[:min(len(values), punchMaxAddrs)] {
		a, err := ma.NewMultiaddr(value)
		if err == nil && !hasProtocol(a, ma.P_CIRCUIT) && !hasProtocol(a, ma.P_P2P) && punchAddrAllowed(a) {
			addrs = append(addrs, a)
		}
	}
	return addrs
}

// fwdPunch runs the initiating side against id.
func (n *Node) fwdPunch(ctx context.Context, id peer.ID) error {
	setup, cancel := context.WithTimeout(ctx, setupTimeout)
	s, release, err := n.openForward(setup, id, "control", punchProtocol)
	cancel()
	if err != nil {
		return fmt.Errorf("punch signaling path: %w", err)
	}
	defer release()
	defer s.Close()
	var lastErr error
	for range punchAttempts {
		s.SetDeadline(time.Now().Add(setupTimeout))
		start := time.Now()
		if err := writeHeader(s, punchMessage{Type: "connect", Addrs: n.punchAddrs()}); err != nil {
			return err
		}
		var reply punchMessage
		if err := readHeader(s, &reply); err != nil {
			return err
		}
		if reply.Type != "connect" {
			return fmt.Errorf("punch: unexpected %q", reply.Type)
		}
		rtt := time.Since(start)
		if err := writeHeader(s, punchMessage{Type: "sync"}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(rtt / 2):
		}
		addrs := parsePunchAddrs(reply.Addrs)
		lastErr = n.simultaneousConnect(ctx, id, addrs, false)
		ok := n.waitDirect(ctx, id, time.Second)
		log.Printf("fwd punch to %s: rtt %v, their addrs %v, ok %v, dial: %v", id, rtt.Round(time.Millisecond), addrs, ok, lastErr)
		if ok {
			return nil
		}
	}
	return errors.Join(errors.New("hole punch through forwarding path failed"), lastErr)
}

// servePunch runs the answering side for a peer that reached us through
// a forwarding path.
func (n *Node) servePunch(s sessionStream, id peer.ID) {
	select {
	case n.punchSlots <- struct{}{}:
		defer func() { <-n.punchSlots }()
	default:
		s.Reset()
		return
	}
	defer s.Close()
	for range punchAttempts {
		s.SetDeadline(time.Now().Add(setupTimeout))
		var msg punchMessage
		if readHeader(s, &msg) != nil || msg.Type != "connect" {
			return
		}
		if writeHeader(s, punchMessage{Type: "connect", Addrs: n.punchAddrs()}) != nil {
			return
		}
		var sync punchMessage
		if readHeader(s, &sync) != nil || sync.Type != "sync" {
			return
		}
		addrs := parsePunchAddrs(msg.Addrs)
		err := n.simultaneousConnect(n.ctx, id, addrs, true)
		log.Printf("fwd punch from %s: their addrs %v, dial: %v", id, addrs, err)
		if n.bestDirect(id) != nil {
			return
		}
	}
}

func (n *Node) simultaneousConnect(parent context.Context, id peer.ID, addrs []ma.Multiaddr, isClient bool) error {
	ctx, cancel := context.WithTimeout(parent, directDialTimeout)
	defer cancel()
	ctx = network.WithSimultaneousConnect(ctx, isClient, "gomesh fwd punch")
	ctx = network.WithForceDirectDial(ctx, "gomesh fwd punch")
	return n.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: addrs})
}

// waitDirect waits up to wait for a usable direct connection to id: the
// other side's dial may be the one that succeeds.
func (n *Node) waitDirect(ctx context.Context, id peer.ID, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if n.bestDirect(id) != nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}
