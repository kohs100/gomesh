package mesh

import (
	"context"
	"log"
	"slices"
	"sync"
	"time"

	"gomesh/internal/registry"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	ma "github.com/multiformats/go-multiaddr"
)

const (
	relayProtection    = "gomesh-relay"
	relayPoll          = time.Second
	reservationTimeout = 5 * time.Second
	maxRelayBackoff    = 30 * time.Second
)

func init() {
	client.ReserveTimeout = reservationTimeout
}

type retryState struct {
	next  time.Time
	delay time.Duration
}

func (s *retryState) retry() {
	s.delay = min(maxRelayBackoff, max(relayPoll, 2*s.delay))
	s.next = time.Now().Add(s.delay)
}

type relayState struct {
	connection   retryState
	connectionID string
	reserve      retryState
	reservation  *client.Reservation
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
		selfRelay := r.IsRelay(n.host.ID())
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
		tcpRelay := preferTCPRelay(r, ids, n.host.ID(), selfRelay)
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

func preferTCPRelay(r *registry.Registry, ids []peer.ID, self peer.ID, selfRelay bool) peer.ID {
	if selfRelay {
		return ""
	}
	for _, id := range ids {
		if id == self {
			continue
		}
		alias, _ := r.Alias(id)
		node, _ := r.Node(alias)
		if slices.ContainsFunc(endpoints(node), func(addr ma.Multiaddr) bool { return hasProtocol(addr, ma.P_TCP) }) {
			return id
		}
	}
	return ""
}

func (n *Node) maintainRelay(id peer.ID, node registry.Node, state *relayState, preferred int, reserve bool) {
	conn := n.bestDirect(id)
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

func (n *Node) connectRelay(id peer.ID, addrs []ma.Multiaddr, preferred int) network.Conn {
	first := slices.DeleteFunc(slices.Clone(addrs), func(addr ma.Multiaddr) bool {
		return !hasProtocol(addr, preferred)
	})
	for _, candidates := range [][]ma.Multiaddr{first, addrs} {
		if len(candidates) == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(n.ctx, directDialTimeout)
		ctx = network.WithForceDirectDial(ctx, "maintain relay connection")
		_ = n.host.Connect(ctx, peer.AddrInfo{ID: id, Addrs: candidates})
		cancel()
		if conn := n.bestDirect(id); conn != nil {
			return conn
		}
	}
	return n.bestDirect(id)
}
