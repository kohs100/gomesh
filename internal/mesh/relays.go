package mesh

import (
	"context"
	"log"
	"net"
	"slices"
	"sync"
	"time"

	"gomesh/internal/registry"
	"gomesh/internal/underlay"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

const (
	relayProtection    = "gomesh-relay"
	relayPoll          = time.Second
	reservationTimeout = 5 * time.Second
	maxRelayBackoff    = 30 * time.Second
	// maxTCPBackoff spaces out TCP attempts to a relay that answered only
	// over QUIC: each one may first close that relay's QUIC connection.
	maxTCPBackoff = 10 * time.Minute
)

// routable reports whether this host has a route to addr's IP: a UDP
// "connect" looks the route up without sending anything. A host without
// IPv6 has none to an IPv6-only relay. Names count as routable. Tests
// replace it.
var routable = func(addr ma.Multiaddr) bool {
	ip, err := manet.ToIP(addr)
	if err != nil {
		return true
	}
	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: ip, Port: 9})
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func init() {
	client.ReserveTimeout = reservationTimeout
}

type retryState struct {
	next  time.Time
	delay time.Duration
}

func (s *retryState) retry() { s.retryUpTo(maxRelayBackoff) }

func (s *retryState) retryUpTo(limit time.Duration) {
	s.delay = min(limit, max(relayPoll, 2*s.delay))
	s.next = time.Now().Add(s.delay)
}

type relayState struct {
	connection   retryState
	connectionID string
	reserve      retryState
	reservation  *client.Reservation
	tcp          retryState // TCP attempts while this relay holds the TCP role
}

func (n *Node) maintain() {
	defer close(n.maintenanceDone)
	ticker := time.NewTicker(relayPoll)
	defer ticker.Stop()
	states := make(map[peer.ID]*relayState)
	var service *relay.Relay
	defer func() {
		if service != nil {
			service.Close()
		}
		for id := range states {
			n.host.ConnManager().Unprotect(id, relayProtection)
		}
	}()
	for n.ctx.Err() == nil {
		r := n.registry.Snapshot()
		selfRelay := r.IsRelay(n.host.ID()) && !n.outbound
		switch {
		case selfRelay && service == nil:
			var err error
			service, err = relay.New(n.host)
			if err != nil {
				log.Printf("start circuit relay: %v", err)
			}
		case !selfRelay && service != nil:
			service.Close()
			service = nil
		}

		ids := r.Relays()
		tcpRelay := n.tcpRelay(r, ids, selfRelay, states)
		for id := range states {
			if !r.IsRelay(id) {
				n.host.ConnManager().Unprotect(id, relayProtection)
				delete(states, id)
			}
		}

		var tasks sync.WaitGroup
		for _, id := range ids {
			if id == n.host.ID() {
				continue
			}
			state := states[id]
			if state == nil {
				state = new(relayState)
				states[id] = state
				n.host.ConnManager().Protect(id, relayProtection)
			}
			alias, _ := r.Alias(id)
			node, _ := r.Node(alias)
			preferred := ma.P_QUIC_V1
			if id == tcpRelay {
				preferred = ma.P_TCP
			}
			tasks.Go(func() { n.maintainRelay(id, node, state, preferred, !selfRelay) })
		}
		tasks.Wait()
		select {
		case <-n.ctx.Done():
			return
		case <-n.relayChanged:
		case <-ticker.C:
		}
	}
}

// tcpRelay picks the relay this node keeps over TCP while the others
// prefer QUIC, so a node behind NAT learns an observed address for each
// transport (punching across the institutional boundary needs the TCP
// one). A relay already connected over TCP keeps the role. Otherwise the
// candidates are relays with a TCP endpoint this host has a route to and
// the underlay rules let it dial; the first one not backing off wins,
// preferring one not yet connected (a relay connected over QUIC must drop
// that connection to take the role, see maintainRelay).
func (n *Node) tcpRelay(r *registry.Registry, ids []peer.ID, selfRelay bool, states map[peer.ID]*relayState) peer.ID {
	if selfRelay {
		return ""
	}
	gate := underlay.Gater{Store: n.registry, Self: n.host.ID()}
	var candidates []peer.ID
	for _, id := range ids {
		if id == n.host.ID() {
			continue
		}
		if n.directTCP(id) {
			return id
		}
		alias, _ := r.Alias(id)
		node, _ := r.Node(alias)
		if slices.ContainsFunc(endpoints(node), func(addr ma.Multiaddr) bool {
			return hasProtocol(addr, ma.P_TCP) && routable(addr) && gate.InterceptAddrDial(id, addr)
		}) {
			candidates = append(candidates, id)
		}
	}
	now := time.Now()
	var idle, connected []peer.ID
	for _, id := range candidates {
		if state := states[id]; state != nil && (now.Before(state.connection.next) || now.Before(state.tcp.next)) {
			continue
		}
		if n.bestDirect(id) == nil {
			idle = append(idle, id)
		} else {
			connected = append(connected, id)
		}
	}
	for _, list := range [][]peer.ID{idle, connected, candidates} {
		if len(list) > 0 {
			return list[0]
		}
	}
	return ""
}

func (n *Node) directTCP(id peer.ID) bool {
	return slices.ContainsFunc(n.host.Network().ConnsToPeer(id), func(c network.Conn) bool {
		return !c.IsClosed() && isDirect(c) && hasProtocol(c.RemoteMultiaddr(), ma.P_TCP)
	})
}

func (n *Node) maintainRelay(id peer.ID, node registry.Node, state *relayState, preferred int, reserve bool) {
	conn := n.bestDirect(id)
	tcpRole := preferred == ma.P_TCP
	if conn != nil && tcpRole && !n.directTCP(id) {
		// The TCP role moved to a relay already connected over QUIC (the
		// first pick had no route or failed). One connection per peer is
		// all the swarm keeps, so reconnect over TCP, but only while the
		// connection carries nothing: a reservation is renewed right after.
		if time.Now().Before(state.tcp.next) || len(conn.GetStreams()) > 0 {
			return
		}
		log.Printf("relay %s: reconnecting over TCP to learn this node's TCP address", id)
		conn.Close()
		conn = nil
	}
	if conn == nil {
		state.reservation = nil
		n.observability.reservations.Delete(id)
		state.connectionID = ""
		state.reserve = retryState{}
		if time.Now().Before(state.connection.next) {
			return
		}
		conn = n.connectRelay(id, endpoints(node), preferred)
		if conn == nil {
			state.connection.retry()
			return
		}
		if tcpRole {
			if n.directTCP(id) {
				state.tcp = retryState{}
			} else {
				state.tcp.retryUpTo(maxTCPBackoff)
			}
		}
	}
	state.connection = retryState{}
	if state.connectionID != conn.ID() {
		state.connectionID = conn.ID()
		state.reservation = nil
		n.observability.reservations.Delete(id)
		state.reserve = retryState{}
	}
	if !reserve {
		state.reservation = nil
		n.observability.reservations.Delete(id)
		state.reserve = retryState{}
		return
	}
	if state.reservation != nil && !time.Now().Before(state.reservation.Expiration) {
		state.reservation = nil
		n.observability.reservations.Delete(id)
	}
	if time.Now().Before(state.reserve.next) {
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, reservationTimeout)
	defer cancel()
	slot, err := client.Reserve(network.WithNoDial(ctx, "reserve over maintained connection"), n.host, peer.AddrInfo{ID: id})
	if err != nil {
		state.reserve.retry()
		return
	}
	state.reservation = slot
	n.observability.reservations.Store(id, slot.Expiration)
	state.reserve = retryState{next: time.Now().Add(max(relayPoll, time.Until(slot.Expiration)/2))}
}

// connectRelay dials the relay's registry endpoints, those of the
// preferred transport first. The swarm dials every address it knows for
// the relay, identify's included (QUIC among them, which its ranker picks
// over TCP), so during the first pass the gater lets through only the
// preferred transport.
func (n *Node) connectRelay(id peer.ID, addrs []ma.Multiaddr, preferred int) network.Conn {
	first := slices.DeleteFunc(slices.Clone(addrs), func(addr ma.Multiaddr) bool {
		return !hasProtocol(addr, preferred)
	})
	for _, candidates := range [][]ma.Multiaddr{first, addrs} {
		if len(candidates) == 0 {
			continue
		}
		if len(candidates) < len(addrs) {
			n.dialOnly.Store(id, preferred)
		}
		ctx, cancel := context.WithTimeout(n.ctx, directDialTimeout)
		ctx = network.WithForceDirectDial(ctx, "maintain relay connection")
		_ = n.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: candidates})
		cancel()
		n.dialOnly.Delete(id)
		if conn := n.bestDirect(id); conn != nil {
			return conn
		}
	}
	return n.bestDirect(id)
}
