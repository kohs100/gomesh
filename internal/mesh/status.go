package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"gomesh/internal/registry"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"golang.org/x/time/rate"
)

const (
	statusSize       = 256 << 10
	discoveryTTL     = 15 * time.Second
	discoveryTimeout = 1200 * time.Millisecond // per relay level, times its depth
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
	routes                     [protocolMaxRelays + 1]atomic.Uint64
	punchSuccess, punchFailure atomic.Uint64
	fwdPunchSuccess            atomic.Uint64
	fwdPunchFailure            atomic.Uint64
	reservations               sync.Map
	statusRate                 *rate.Limiter
	discoveryMu                sync.Mutex
	walk                       *relayWalk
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
	ActiveSessions []int                    `json:"active_sessions_by_hop_count"`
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
	RouteCounts    []uint64                 `json:"sessions_by_hop_count"`
	PunchSuccess   uint64                   `json:"dcutr_success"`
	PunchFailure   uint64                   `json:"dcutr_failure"`
	FwdPunchOK     uint64                   `json:"fwd_punch_success"`
	FwdPunchFailed uint64                   `json:"fwd_punch_failure"`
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
	s.ActiveSessions = trimCounts(s.ActiveSessions)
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
	for i := range n.observability.routes {
		s.RouteCounts = append(s.RouteCounts, n.observability.routes[i].Load())
	}
	s.RouteCounts = trimCounts(s.RouteCounts)
	s.PunchSuccess = n.observability.punchSuccess.Load()
	s.PunchFailure = n.observability.punchFailure.Load()
	s.FwdPunchOK = n.observability.fwdPunchSuccess.Load()
	s.FwdPunchFailed = n.observability.fwdPunchFailure.Load()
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

// trimCounts drops trailing zero buckets (but keeps direct, index 0), so
// status shows only the path lengths in use.
func trimCounts[T int | uint64](counts []T) []T {
	end := len(counts)
	for end > 1 && counts[end-1] == 0 {
		end--
	}
	return counts[:end]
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
	if self, _ := n.registry.Self(); alias == "" || alias == self {
		return n.status(), nil
	}
	s, release, err := n.openSession(ctx, alias, request{Service: "status"}, "control", true)
	if err != nil {
		return nodeStatus{}, err
	}
	defer release()
	defer s.Close()
	s.SetDeadline(time.Now().Add(setupTimeout))
	s.CloseWrite()
	return decodeStatus(s)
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
