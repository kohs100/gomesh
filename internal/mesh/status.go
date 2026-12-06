package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"gomesh/internal/registry"
	"io"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"
	"golang.org/x/time/rate"
)

const (
	statusSize       = 256 << 10
	discoveryTTL     = 15 * time.Second
	discoveryTimeout = 1200 * time.Millisecond
	statusParallel   = 8
)

type routeKey struct {
	target peer.ID
	class  string
}

type cachedPath struct {
	relays  []peer.ID
	expires time.Time
}

type telemetry struct {
	services                   map[string]*atomic.Int64
	goodPaths                  map[routeKey]cachedPath
	routes                     [3]atomic.Uint64
	punchSuccess, punchFailure atomic.Uint64
	reservations               sync.Map
	statusRate                 *rate.Limiter
	discoveryMu                sync.Mutex
	discoveryAt                time.Time
	hints                      relayHints
}

type connectionStatus struct {
	Peer      peer.ID   `json:"peer"`
	Mode      string    `json:"mode"`
	Transport string    `json:"transport"`
	Since     time.Time `json:"since"`
}

type serviceStatus struct {
	State  string `json:"state"`
	Active int64  `json:"active"`
}

type nodeStatus struct {
	ActiveSessions [3]int                   `json:"active_sessions_by_hop_count"`
	Forwarded      []registry.SessionView   `json:"forwarded_sessions,omitempty"`
	Truncated      bool                     `json:"truncated,omitempty"`
	Revision       uint64                   `json:"registry_revision"`
	FromCache      bool                     `json:"started_from_cache"`
	Fetched        time.Time                `json:"last_registry_fetch"`
	CPUSecs        float64                  `json:"cpu_seconds"`
	Memory         uint64                   `json:"go_memory_bytes"`
	Services       map[string]serviceStatus `json:"services"`
	Connections    []connectionStatus       `json:"connections"`
	Reservations   map[string]time.Time     `json:"reservations"`
	RouteCounts    [3]uint64                `json:"sessions_by_hop_count"`
	PunchSuccess   uint64                   `json:"dcutr_success"`
	PunchFailure   uint64                   `json:"dcutr_failure"`
	Relay          *relayStatus             `json:"relay,omitempty"`
}

type relayStatus struct {
	Limits  RelayLimits `json:"limits"`
	Active  int         `json:"active_sessions"`
	Pending int         `json:"pending_sessions"`
	Bytes   [2]uint64   `json:"forwarded_bytes_by_direction"`
}

func (n *Node) status() nodeStatus {
	r := n.registry.Snapshot()
	fetch := n.registry.Status()
	s := nodeStatus{Revision: r.Revision(), FromCache: fetch.StartedFromCache, Fetched: fetch.LastSuccess,
		Services: map[string]serviceStatus{"status": {State: "available"}}, Reservations: make(map[string]time.Time)}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	s.Memory = memory.Sys
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		s.CPUSecs = float64(usage.Utime.Nano()+usage.Stime.Nano()) / float64(time.Second)
	}
	for _, svc := range n.config.Services {
		state := serviceStatus{State: "configured", Active: n.observability.services[svc.Name].Load()}
		if state.Active > 0 {
			state.State = "running"
		}
		s.Services[svc.Name] = state
	}
	s.ActiveSessions, s.Forwarded, s.Truncated = n.registry.SessionStatus(256)
	for _, conn := range n.host.Network().Conns() {
		if len(s.Connections) >= 512 {
			s.Truncated = true
			break
		}
		if !r.HasPeer(conn.RemotePeer()) || conn.IsClosed() {
			continue
		}
		c := connectionStatus{Peer: conn.RemotePeer(), Mode: "direct", Transport: "tcp", Since: conn.Stat().Opened}
		if !isDirect(conn) {
			c.Mode = "circuit-signaling"
		}
		if hasProtocol(conn.RemoteMultiaddr(), ma.P_QUIC_V1) {
			c.Transport = "quic"
		}
		s.Connections = append(s.Connections, c)
	}
	n.observability.reservations.Range(func(key, value any) bool {
		id, expiry := key.(peer.ID), value.(time.Time)
		if r.IsRelay(id) && time.Now().Before(expiry) {
			s.Reservations[id.String()] = expiry
		}
		return true
	})
	for i := range s.RouteCounts {
		s.RouteCounts[i] = n.observability.routes[i].Load()
	}
	s.PunchSuccess = n.observability.punchSuccess.Load()
	s.PunchFailure = n.observability.punchFailure.Load()
	if r.IsRelay(n.host.ID()) {
		f := n.forward
		f.mu.Lock()
		s.Relay = &relayStatus{Limits: n.config.RelayService.Limits, Active: f.total, Pending: len(f.pending)}
		f.mu.Unlock()
		for i := range s.Relay.Bytes {
			s.Relay.Bytes[i] = f.bytes[i].Load()
		}
	}
	return s
}

func (n *Node) serveStatus(s sessionStream) {
	if !n.observability.statusRate.Allow() {
		writeHeader(s, response{relayOverloaded})
		return
	}
	data, err := json.Marshal(n.status())
	if err != nil || len(data) > statusSize || writeHeader(s, response{okCode}) != nil {
		s.Reset()
		return
	}
	if _, err := s.Write(data); err != nil {
		s.Reset()
	}
}

func decodeStatus(s io.Reader) (nodeStatus, error) {
	var value nodeStatus
	data, err := io.ReadAll(io.LimitReader(s, statusSize+1))
	if err != nil {
		return value, err
	}
	if len(data) > statusSize {
		return value, errors.New("status response exceeds size limit")
	}
	return value, json.Unmarshal(data, &value)
}

func (n *Node) queryStatus(ctx context.Context, alias string) (nodeStatus, error) {
	if alias == "" || alias == n.config.Node.Alias {
		return n.status(), nil
	}
	s, release, err := n.openSession(ctx, alias, request{Service: "status"}, "control")
	if err != nil {
		return nodeStatus{}, err
	}
	defer release()
	defer s.Close()
	s.SetDeadline(time.Now().Add(setupTimeout))
	s.CloseWrite()
	return decodeStatus(s)
}

func (n *Node) openBootstrap(ctx context.Context, target peer.ID, class string, proto protocol.ID) (sessionStream, func(), error) {
	r := n.registry.Snapshot()
	for _, id := range r.Relays() {
		if id == target || id == n.host.ID() || !r.AllowsRelay(class, id) || n.bestDirect(id) == nil {
			continue
		}
		s, release, err := n.forwardPath(ctx, target, class, []peer.ID{id})
		if err != nil {
			continue
		}
		if err := writeHeader(s, sessionKind{proto}); err != nil {
			s.Reset()
			release()
			continue
		}
		n.observability.routes[1].Add(1)
		return s, release, nil
	}
	return nil, nil, sessionError(noRoute)
}

func (n *Node) probeRelay(ctx context.Context, id peer.ID) (nodeStatus, error) {
	var s sessionStream
	var release func()
	var err error
	if conn := n.bestDirect(id); conn != nil {
		s, err = openStream(ctx, conn, statusProtocol)
		release = func() {}
	} else {
		s, release, err = n.openBootstrap(ctx, id, "control", statusProtocol)
	}
	if err != nil {
		return nodeStatus{}, err
	}
	defer release()
	defer s.Close()
	if err := writeHeader(s, request{Service: "status"}); err != nil {
		return nodeStatus{}, err
	}
	var reply response
	if err := readHeader(s, &reply); err != nil {
		return nodeStatus{}, err
	}
	if reply.Code != okCode {
		return nodeStatus{}, sessionError(reply.Code)
	}
	return decodeStatus(s)
}

type relayHints map[peer.ID]nodeStatus

func (h relayHints) available(id peer.ID) float64 {
	relay := h[id].Relay
	if relay == nil {
		return 0
	}
	rate, _ := bandwidth(relay.Limits.Bandwidth)
	if rate == 0 {
		return 1e15 / float64(relay.Active+1)
	}
	return rate / float64(relay.Active+1)
}

func (h relayHints) paths(target peer.ID, firstHops, relays []peer.ID) [][]peer.ID {
	var paths [][]peer.ID
	for _, first := range firstHops {
		if h.connected(first, target) {
			paths = append(paths, []peer.ID{first})
		}
	}
	for _, first := range firstHops {
		for _, second := range relays {
			if first != second && h.connected(first, second) && h.connected(second, target) {
				paths = append(paths, []peer.ID{first, second})
			}
		}
	}
	slices.SortStableFunc(paths, func(a, b []peer.ID) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		capacity := func(path []peer.ID) float64 {
			bps := h.available(path[0])
			for _, id := range path[1:] {
				bps = min(bps, h.available(id))
			}
			return bps
		}
		switch {
		case capacity(a) > capacity(b):
			return -1
		case capacity(a) < capacity(b):
			return 1
		default:
			return 0
		}
	})
	return paths
}

func (h relayHints) connected(from, to peer.ID) bool {
	return slices.ContainsFunc(h[from].Connections, func(c connectionStatus) bool { return c.Peer == to && c.Mode == "direct" })
}

func parallelItems[T any](ctx context.Context, items []T, work func(T)) {
	queue := make(chan T, len(items))
	for _, item := range items {
		queue <- item
	}
	close(queue)
	var wg sync.WaitGroup
	for range min(statusParallel, len(items)) {
		wg.Go(func() {
			for item := range queue {
				if ctx.Err() != nil {
					return
				}
				work(item)
			}
		})
	}
	wg.Wait()
}

func (n *Node) discover(parent context.Context) relayHints {
	t := &n.observability
	t.discoveryMu.Lock()
	if time.Since(t.discoveryAt) < discoveryTTL {
		hints := t.hints
		t.discoveryMu.Unlock()
		return hints
	}
	t.discoveryMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, discoveryTimeout)
	defer cancel()
	hints := make(relayHints)
	var mu sync.Mutex
	parallelItems(ctx, n.registry.Snapshot().Relays(), func(id peer.ID) {
		if id == n.host.ID() {
			return
		}
		status, err := n.probeRelay(ctx, id)
		if err == nil {
			mu.Lock()
			hints[id] = status
			mu.Unlock()
		}
	})
	t.discoveryMu.Lock()
	t.hints, t.discoveryAt = hints, time.Now()
	t.discoveryMu.Unlock()
	return hints
}
