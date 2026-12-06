package mesh

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"golang.org/x/time/rate"
)

const (
	pendingForwards      = 32
	defaultMaxForwards   = 128
	maxForwardsPerSource = 16
	forwardIdle          = 30 * time.Minute
)

type forwardLimits struct {
	bytes      [2]atomic.Uint64
	pending    chan struct{}
	mu         sync.Mutex
	active     map[peer.ID]int
	total      int
	max        int
	bandwidth  [2]*rate.Limiter
	perSession float64
}

func newForwardLimits(config RelayLimits) *forwardLimits {
	total, _ := bandwidth(config.Bandwidth)
	session, _ := bandwidth(config.PerSessionBandwidth)
	maxSessions := config.MaxSessions
	if maxSessions == 0 {
		maxSessions = defaultMaxForwards
	}
	return &forwardLimits{
		pending: make(chan struct{}, pendingForwards), active: make(map[peer.ID]int),
		max: maxSessions, bandwidth: [2]*rate.Limiter{newLimiter(total), newLimiter(total)}, perSession: session,
	}
}

func newLimiter(bytesPerSecond float64) *rate.Limiter {
	if bytesPerSecond == 0 {
		return nil
	}
	return rate.NewLimiter(rate.Limit(bytesPerSecond), max(1, int(min(32768, bytesPerSecond/10))))
}

func (f *forwardLimits) takePending() bool {
	select {
	case f.pending <- struct{}{}:
		return true
	default:
		return false
	}
}

func (f *forwardLimits) releasePending() { <-f.pending }

func (f *forwardLimits) takeSession(source peer.ID) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.total >= f.max || f.active[source] >= maxForwardsPerSource {
		return nil
	}
	f.total++
	f.active[source]++
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.total--
		f.active[source]--
		if f.active[source] == 0 {
			delete(f.active, source)
		}
	}
}

type shapedStream struct {
	network.Stream
	ctx      context.Context
	limits   [2]*rate.Limiter
	activity *atomic.Int64
	count    *atomic.Uint64
}

func (s shapedStream) Write(data []byte) (int, error) {
	var written int
	for len(data) != 0 {
		size := len(data)
		for _, limit := range s.limits {
			if limit != nil {
				size = min(size, limit.Burst())
			}
		}
		for _, limit := range s.limits {
			if limit != nil {
				if err := limit.WaitN(s.ctx, size); err != nil {
					return written, err
				}
			}
		}
		n, err := s.Stream.Write(data[:size])
		written += n
		if n > 0 {
			s.activity.Store(time.Now().UnixNano())
			s.count.Add(uint64(n))
		}
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		data = data[n:]
	}
	return written, nil
}

func (f *forwardLimits) relay(parent context.Context, a, b network.Stream) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	abort := func() { cancel(); a.Reset(); b.Reset() }
	var activity atomic.Int64
	activity.Store(time.Now().UnixNano())
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				if parent.Err() != nil {
					abort()
				}
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, activity.Load())) >= forwardIdle {
					abort()
					return
				}
			}
		}
	}()
	up := shapedStream{a, ctx, [2]*rate.Limiter{f.bandwidth[0], newLimiter(f.perSession)}, &activity, &f.bytes[0]}
	down := shapedStream{b, ctx, [2]*rate.Limiter{f.bandwidth[1], newLimiter(f.perSession)}, &activity, &f.bytes[1]}
	bridge(up, down, abort)
}
