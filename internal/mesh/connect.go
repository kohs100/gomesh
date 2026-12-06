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
	dialBackoff       = 3 * time.Second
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

func (n *Node) establishDirect(id peer.ID) (network.Conn, error) {
	if conn := n.bestDirect(id); conn != nil {
		return conn, nil
	}
	snapshot := n.registry.Snapshot()
	alias, ok := snapshot.Alias(id)
	if !ok {
		return nil, errors.New("peer is no longer registered")
	}
	n.dialMu.Lock()
	now := time.Now()
	for failed, until := range n.failedDials {
		if !now.Before(until) {
			delete(n.failedDials, failed)
		}
	}
	_, backedOff := n.failedDials[id]
	n.dialMu.Unlock()
	if backedOff {
		return nil, errors.New("recent direct dial failed")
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
	n.dialMu.Lock()
	if n.registry.Snapshot() == snapshot {
		n.failedDials[id] = time.Now().Add(dialBackoff)
	}
	n.dialMu.Unlock()
	return nil, errors.Join(errors.New("no usable direct connection"), directErr, punchErr)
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
