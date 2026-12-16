package mesh

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gomesh/internal/registry"
	"gomesh/internal/underlay"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"
)

const (
	directDialTimeout = 1500 * time.Millisecond
	punchGrace        = 5 * time.Second
	// directRetry is how long after a failed direct attempt the next one is
	// made. Meanwhile sessions that allow fwd use it at once, and the retry
	// itself runs in the background.
	directRetry    = 30 * time.Second
	upgradeTimeout = 20 * time.Second
)

func isDirect(c network.Conn) bool {
	return !hasProtocol(c.RemoteMultiaddr(), ma.P_CIRCUIT)
}

func hasProtocol(addr ma.Multiaddr, code int) bool {
	_, err := addr.ValueForProtocol(code)
	return err == nil
}

func (n *Node) bestDirect(id peer.ID) network.Conn {
	gate := underlay.Gater{Store: n.registry, Alias: n.config.Node.Alias}
	var chosen network.Conn
	for _, c := range n.host.Network().ConnsToPeer(id) {
		if c.IsClosed() || !isDirect(c) || !gate.InterceptAddrDial(id, c.RemoteMultiaddr()) {
			continue
		}
		if hasProtocol(c.RemoteMultiaddr(), ma.P_QUIC_V1) {
			return c
		}
		chosen = c
	}
	return chosen
}

func (n *Node) direct(ctx context.Context, alias string, id peer.ID) (network.Conn, error) {
	if conn := n.bestDirect(id); conn != nil {
		return conn, nil
	}
	calls := n.dials.DoChan(string(id), func() (any, error) {
		return n.establishDirect(id)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-calls:
		if result.Err != nil {
			return nil, fmt.Errorf("direct connection to %s: %w", alias, result.Err)
		}
		if conn := n.bestDirect(id); conn != nil {
			return conn, nil
		}
		return nil, fmt.Errorf("direct connection to %s closed", alias)
	}
}

func endpoints(node registry.Node) []ma.Multiaddr {
	addrs := make([]ma.Multiaddr, 0, len(node.Endpoints))
	for _, endpoint := range node.Endpoints {
		addr, _ := peer.SplitAddr(ma.StringCast(endpoint))
		if len(addr) != 0 {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

// directFailed reports whether the last direct attempt to id failed (and
// no direct connection has come up since).
func (n *Node) directFailed(id peer.ID) bool {
	n.dialMu.Lock()
	defer n.dialMu.Unlock()
	_, failed := n.failedDials[id]
	return failed
}

// directRetryDue reports whether a direct attempt to id may be made now.
func (n *Node) directRetryDue(id peer.ID) bool {
	n.dialMu.Lock()
	defer n.dialMu.Unlock()
	retry, failed := n.failedDials[id]
	return !failed || !time.Now().Before(retry)
}

// recordDirect notes the outcome of a direct attempt. A failure seen under
// an older registry snapshot is dropped: the refresh cleared the state.
func (n *Node) recordDirect(id peer.ID, ok bool, snapshot *registry.Registry) {
	n.dialMu.Lock()
	defer n.dialMu.Unlock()
	switch {
	case ok:
		delete(n.failedDials, id)
	case n.registry.Snapshot() == snapshot:
		n.failedDials[id] = time.Now().Add(directRetry)
	}
}

// establishDirect is the synchronous direct attempt: dial, then DCUtR.
func (n *Node) establishDirect(id peer.ID) (network.Conn, error) {
	if conn := n.bestDirect(id); conn != nil {
		return conn, nil
	}
	if !n.directRetryDue(id) {
		return nil, errors.New("recent direct dial failed")
	}
	snapshot := n.registry.Snapshot()
	conn, err := n.tryDirect(id)
	n.recordDirect(id, conn != nil, snapshot)
	return conn, err
}

func (n *Node) tryDirect(id peer.ID) (network.Conn, error) {
	snapshot := n.registry.Snapshot()
	alias, ok := snapshot.Alias(id)
	if !ok {
		return nil, errors.New("peer is no longer registered")
	}
	target, _ := snapshot.Node(alias)
	n.host.Peerstore().AddAddrs(id, endpoints(target), peerstore.TempAddrTTL)
	ctx, cancel := context.WithTimeout(n.ctx, directDialTimeout)
	_, directErr := n.host.Network().DialPeer(network.WithForceDirectDial(ctx, "gomesh direct session"), id)
	cancel()
	if conn := n.bestDirect(id); conn != nil {
		return conn, nil
	}
	conn, punchErr := n.punch(id)
	if conn != nil {
		n.observability.punchSuccess.Add(1)
		return conn, nil
	}
	n.observability.punchFailure.Add(1)
	return nil, errors.Join(errors.New("no usable direct connection"), directErr, punchErr)
}

// startUpgrade tries, in the background, to replace forwarding to id with a
// direct connection: dial and DCUtR (unless they just failed), then a hole
// punch signaled through the forwarding path. Sessions already open stay
// on their path; later ones use the direct connection.
func (n *Node) startUpgrade(id peer.ID, justFailed bool) {
	if !justFailed && !n.directRetryDue(id) {
		return
	}
	n.upgrades.DoChan(string(id), func() (any, error) { return nil, n.upgrade(id, justFailed) })
}

// upgrade is startUpgrade's work, run synchronously.
func (n *Node) upgrade(id peer.ID, justFailed bool) error {
	if n.bestDirect(id) != nil {
		return nil
	}
	snapshot := n.registry.Snapshot()
	if !justFailed {
		if conn, _ := n.tryDirect(id); conn != nil {
			n.recordDirect(id, true, snapshot)
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(n.ctx, upgradeTimeout)
	defer cancel()
	err := n.fwdPunch(ctx, id)
	if err == nil {
		n.observability.fwdPunchSuccess.Add(1)
	} else {
		n.observability.fwdPunchFailure.Add(1)
	}
	n.recordDirect(id, err == nil, snapshot)
	return err
}

func (n *Node) punch(id peer.ID) (network.Conn, error) {
	ctx, cancel := context.WithTimeout(n.ctx, punchGrace)
	defer cancel()
	var circuits []ma.Multiaddr
	for _, relay := range n.registry.Snapshot().Relays() {
		if relay != id && relay != n.host.ID() && n.bestDirect(relay) != nil {
			circuits = append(circuits, ma.StringCast("/p2p/"+relay.String()+"/p2p-circuit"))
		}
	}
	if len(circuits) == 0 {
		return nil, errors.New("no connected relay for DCUtR")
	}
	n.host.Peerstore().AddAddrs(id, circuits, punchGrace)
	_, err := n.host.Network().DialPeer(network.WithAllowLimitedConn(ctx, "DCUtR signaling"), id)
	if err != nil {
		return n.bestDirect(id), err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if conn := n.bestDirect(id); conn != nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("DCUtR grace expired: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
