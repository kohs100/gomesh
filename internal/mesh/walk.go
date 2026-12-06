package mesh

import (
	"context"
	"iter"
	"slices"
	"sync"
	"time"

	"gomesh/internal/registry"

	"github.com/libp2p/go-libp2p/core/peer"
)

// relayWalk is a breadth-first walk of the relay graph, built from status
// answers. Level 1 holds the relays this node is directly connected to.
// Level d+1 holds relays that a level-d relay reports a direct connection
// to, queried through the route that reached that level-d relay, so no
// relay is ever asked through a path nobody reported. Levels are taken
// only when a search needs them and kept for discoveryTTL. Answers are
// hints: a path built from them may still fail and the next one is tried.
type relayWalk struct {
	mu       sync.Mutex
	registry *registry.Registry
	expires  time.Time
	status   map[peer.ID]nodeStatus
	route    map[peer.ID][]peer.ID // relays in front of this relay; empty for level 1
	tried    map[peer.ID]bool
	levels   [][]peer.ID
	ended    bool // the last level was empty: nothing more to reach
}

// statusProbe asks relay id for its status through route (empty = over
// the direct connection).
type statusProbe func(ctx context.Context, id peer.ID, route []peer.ID) (nodeStatus, error)

func newRelayWalk(r *registry.Registry) *relayWalk {
	return &relayWalk{
		registry: r, expires: time.Now().Add(discoveryTTL),
		status: make(map[peer.ID]nodeStatus), route: make(map[peer.ID][]peer.ID), tried: make(map[peer.ID]bool),
	}
}

// currentWalk returns the cached walk, or a fresh one if it expired or the
// registry changed.
func (n *Node) currentWalk() *relayWalk {
	r := n.registry.Snapshot()
	t := &n.observability
	t.discoveryMu.Lock()
	defer t.discoveryMu.Unlock()
	if t.walk == nil || t.walk.registry != r || time.Now().After(t.walk.expires) {
		t.walk = newRelayWalk(r)
	}
	return t.walk
}

// walkPaths yields forwarding paths to target, shortest first, taking the
// next relay level only after the paths found so far were all tried.
func (n *Node) walkPaths(ctx context.Context, target peer.ID, class string, maxHops int) iter.Seq[[]peer.ID] {
	return func(yield func([]peer.ID) bool) {
		w := n.currentWalk()
		for depth := 1; depth <= maxHops; depth++ {
			if !w.expand(ctx, depth, n.host.ID(), n.connectedRelays, n.probeStatus) {
				return
			}
			for _, path := range w.paths(depth, target, class) {
				if !yield(path) {
					return
				}
			}
		}
	}
}

func (n *Node) connectedRelays() []peer.ID {
	return slices.DeleteFunc(n.registry.Snapshot().Relays(), func(id peer.ID) bool {
		return id == n.host.ID() || n.bestDirect(id) == nil
	})
}

// expand makes sure the walk has depth levels, reporting false when that
// level does not exist (or could not be taken before ctx ended).
func (w *relayWalk) expand(ctx context.Context, depth int, self peer.ID, connected func() []peer.ID, probe statusProbe) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(w.levels) < depth {
		if w.ended || ctx.Err() != nil {
			return false
		}
		// Candidates for the next level, each with the routes that can reach
		// it: through every relay of the current level that reports it.
		next := len(w.levels) + 1
		var candidates []peer.ID
		routes := make(map[peer.ID][][]peer.ID)
		if next == 1 {
			for _, id := range connected() {
				if w.registry.IsRelay(id) && !w.tried[id] {
					candidates = append(candidates, id)
					routes[id] = [][]peer.ID{nil}
				}
			}
		} else {
			for _, parent := range w.levels[next-2] {
				for _, c := range w.status[parent].Connections {
					id := c.Peer
					if c.Mode != "direct" || id == self || w.tried[id] || !w.registry.IsRelay(id) {
						continue
					}
					if _, ok := routes[id]; !ok {
						candidates = append(candidates, id)
					}
					routes[id] = append(routes[id], append(slices.Clone(w.route[parent]), parent))
				}
			}
		}
		level, ok := w.take(ctx, next, candidates, routes, probe)
		if !ok {
			return false
		}
		w.levels = append(w.levels, level)
		if len(level) == 0 {
			w.ended = true
			return false
		}
	}
	return true
}

// take probes the candidates in parallel, each through its routes in order
// until one answers. The level gets more time the deeper it is.
func (w *relayWalk) take(parent context.Context, depth int, candidates []peer.ID, routes map[peer.ID][][]peer.ID, probe statusProbe) ([]peer.ID, bool) {
	ctx, cancel := context.WithTimeout(parent, time.Duration(depth)*discoveryTimeout)
	defer cancel()
	var mu sync.Mutex
	answered := make(map[peer.ID][]peer.ID)
	statuses := make(map[peer.ID]nodeStatus)
	parallelItems(ctx, candidates, func(id peer.ID) {
		for _, route := range routes[id] {
			if ctx.Err() != nil {
				return
			}
			status, err := probe(ctx, id, route)
			if err == nil {
				mu.Lock()
				answered[id], statuses[id] = route, status
				mu.Unlock()
				return
			}
		}
	})
	if parent.Err() != nil {
		// The caller gave up; keep nothing so the next search retakes the level.
		return nil, false
	}
	var level []peer.ID
	for _, id := range candidates {
		w.tried[id] = true
		if route, ok := answered[id]; ok {
			level = append(level, id)
			w.route[id], w.status[id] = route, statuses[id]
		}
	}
	return level, true
}

// paths lists the paths whose last relay is at depth and reports a direct
// connection to target, best estimated capacity first.
func (w *relayWalk) paths(depth int, target peer.ID, class string) [][]peer.ID {
	w.mu.Lock()
	defer w.mu.Unlock()
	if depth > len(w.levels) {
		return nil
	}
	var paths [][]peer.ID
	for _, last := range w.levels[depth-1] {
		path := append(slices.Clone(w.route[last]), last)
		if last == target || slices.Contains(path, target) || !connectedTo(w.status[last], target) {
			continue
		}
		if !slices.ContainsFunc(path, func(id peer.ID) bool { return !w.registry.AllowsRelay(class, id) }) {
			paths = append(paths, path)
		}
	}
	capacity := func(path []peer.ID) float64 {
		bps := available(w.status[path[0]])
		for _, id := range path[1:] {
			bps = min(bps, available(w.status[id]))
		}
		return bps
	}
	slices.SortStableFunc(paths, func(a, b []peer.ID) int {
		switch ca, cb := capacity(a), capacity(b); {
		case ca > cb:
			return -1
		case ca < cb:
			return 1
		}
		return 0
	})
	return paths
}

func connectedTo(status nodeStatus, id peer.ID) bool {
	return slices.ContainsFunc(status.Connections, func(c connectionStatus) bool { return c.Peer == id && c.Mode == "direct" })
}

// available estimates a relay's spare bandwidth per new session.
func available(status nodeStatus) float64 {
	relay := status.Relay
	if relay == nil {
		return 0
	}
	rate, _ := bandwidth(relay.Limits.Bandwidth)
	if rate == 0 {
		return 1e15 / float64(relay.Active+1)
	}
	return rate / float64(relay.Active+1)
}

// probeStatus asks a relay for its status over the direct connection, or
// through route with the control class. It never starts a path search, so
// the walk cannot call itself.
func (n *Node) probeStatus(ctx context.Context, id peer.ID, route []peer.ID) (nodeStatus, error) {
	var s sessionStream
	release := func() {}
	if len(route) == 0 {
		conn := n.bestDirect(id)
		if conn == nil {
			return nodeStatus{}, sessionError(nextNotConnected)
		}
		stream, err := openStream(ctx, conn, statusProtocol)
		if err != nil {
			return nodeStatus{}, err
		}
		s = stream
	} else {
		stream, done, err := n.forwardPath(ctx, id, "control", route)
		if err != nil {
			return nodeStatus{}, err
		}
		s, release = stream, done
		if err := writeHeader(s, sessionKind{statusProtocol}); err != nil {
			s.Reset()
			release()
			return nodeStatus{}, err
		}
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
