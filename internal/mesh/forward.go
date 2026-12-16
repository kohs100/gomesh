package mesh

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"slices"
	"sync"
	"time"

	"gomesh/internal/registry"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/sec"
)

const (
	fwdProtocol   = "/gomesh/fwd/1"
	fwdInProtocol = "/gomesh/fwd-in/1"
	// protocolMaxRelays only rejects malformed requests: loops, relay
	// limits and the setup deadline already bound what a path can cost a
	// relay. How long a path to use is the sender's choice
	// (forwarding.max_relay_hops).
	protocolMaxRelays   = 8
	defaultMaxRelayHops = 3
	forwardHopTimeout   = time.Second
	targetNotConnected  = "TARGET_NOT_CONNECTED"
	nextNotConnected    = "NEXT_HOP_NOT_CONNECTED"
	relayOverloaded     = "RELAY_OVERLOADED"
	relayDenied         = "RELAY_POLICY_DENIED"
	noRoute             = "NO_ROUTE"
	handshakeTimeout    = "HANDSHAKE_TIMEOUT"
)

type forwardHeader struct {
	Source peer.ID   `json:"src"`
	Target peer.ID   `json:"target"`
	Class  string    `json:"class"`
	Past   []peer.ID `json:"past,omitempty"`
	Hops   []peer.ID `json:"hops,omitempty"`
}

type sessionKind struct {
	Protocol protocol.ID `json:"protocol"`
}

type streamConn struct{ network.Stream }

func (c streamConn) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (c streamConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

type encryptedStream struct {
	sec.SecureConn
	stream network.Stream
	relays int // path length, for the sending side's route counters
}

func (s encryptedStream) Reset() error { return s.stream.Reset() }

// Noise writes complete records synchronously, so no extra flush is needed.
func (s encryptedStream) CloseWrite() error { return s.stream.CloseWrite() }

func (n *Node) openForward(ctx context.Context, target peer.ID, class string, proto protocol.ID) (sessionStream, func(), error) {
	r := n.registry.Snapshot()
	maxHops := n.config.Forwarding.MaxRelayHops
	relays := slices.DeleteFunc(r.Relays(), func(id peer.ID) bool {
		return id == n.host.ID() || id == target || !r.AllowsRelay(class, id)
	})
	firstHops := slices.DeleteFunc(slices.Clone(relays), func(id peer.ID) bool {
		return n.bestDirect(id) == nil
	})
	key := routeKey{target, class}
	t := &n.observability
	t.discoveryMu.Lock()
	cached := t.goodPaths[key]
	t.discoveryMu.Unlock()
	seen := make(map[string]bool)
	var attempts int
	var lastErr error = sessionError(noRoute)
	try := func(path []peer.ID) (sessionStream, func(), bool) {
		if len(path) == 0 || len(path) > maxHops || n.bestDirect(path[0]) == nil || ctx.Err() != nil || attempts >= 32 {
			return nil, nil, false
		}
		pathKey := fmt.Sprint(path)
		if seen[pathKey] {
			return nil, nil, false
		}
		seen[pathKey] = true
		attempts++
		stream, release, err := n.forwardPath(ctx, target, class, path)
		if err != nil {
			lastErr = err
			return nil, nil, false
		}
		if err := writeHeader(stream, sessionKind{proto}); err != nil {
			lastErr = err
			stream.Reset()
			release()
			return nil, nil, false
		}
		t.discoveryMu.Lock()
		if t.goodPaths == nil {
			t.goodPaths = make(map[routeKey]cachedPath)
		}
		if r == n.registry.Snapshot() {
			t.goodPaths[key] = cachedPath{slices.Clone(path), time.Now().Add(discoveryTTL)}
		}
		t.discoveryMu.Unlock()
		return stream, release, true
	}
	if len(cached.relays) != 0 && time.Now().Before(cached.expires) {
		if stream, release, ok := try(cached.relays); ok {
			return stream, release, nil
		}
		// Drop the failed path so later sessions go straight to discovery,
		// unless another session has already cached a different one.
		t.discoveryMu.Lock()
		if current, ok := t.goodPaths[key]; ok && slices.Equal(current.relays, cached.relays) {
			delete(t.goodPaths, key)
		}
		t.discoveryMu.Unlock()
	}
	for path := range n.walkPaths(ctx, target, class, maxHops) {
		if stream, release, ok := try(path); ok {
			return stream, release, nil
		}
		if ctx.Err() != nil || attempts >= 32 {
			break
		}
	}
	for path := range blindPaths(firstHops, relays, maxHops) {
		if ctx.Err() != nil || attempts >= 32 {
			break
		}
		if stream, release, ok := try(path); ok {
			return stream, release, nil
		}
	}
	return nil, nil, fmt.Errorf("forward to %s: %w", target, errors.Join(lastErr, ctx.Err()))
}

// blindPaths are tried when the relay walk found nothing that works (for
// example a relay refused its status query): every connected relay, then
// every connected relay followed by one more.
func blindPaths(firstHops, relays []peer.ID, maxHops int) iter.Seq[[]peer.ID] {
	return func(yield func([]peer.ID) bool) {
		for _, first := range firstHops {
			if !yield([]peer.ID{first}) {
				return
			}
		}
		if maxHops < 2 {
			return
		}
		for _, first := range firstHops {
			for _, second := range relays {
				if first != second && !yield([]peer.ID{first, second}) {
					return
				}
			}
		}
	}
}

func (n *Node) forwardPath(ctx context.Context, target peer.ID, class string, path []peer.ID) (sessionStream, func(), error) {
	conn := n.bestDirect(path[0])
	if conn == nil {
		return nil, nil, sessionError(nextNotConnected)
	}
	setup, cancel := context.WithTimeout(ctx, time.Duration(len(path)+1)*forwardHopTimeout)
	defer cancel()
	s, err := openStream(setup, conn, fwdProtocol)
	if err != nil {
		return nil, nil, err
	}
	release, err := n.registry.Admit(registry.Session{
		SourcePeer: n.host.ID(), TargetPeer: target, Path: path, Close: s.Reset,
	}, func(r *registry.Registry) error {
		for _, id := range path {
			if !r.AllowsRelay(class, id) {
				return sessionError(relayDenied)
			}
		}
		return nil
	})
	if err != nil {
		s.Reset()
		return nil, nil, err
	}
	success := false
	defer func() {
		if !success {
			s.Reset()
			release()
		}
	}()
	header := forwardHeader{Source: n.host.ID(), Target: target, Class: class, Hops: path[1:]}
	if err := writeHeader(s, header); err != nil {
		return nil, nil, err
	}
	if err := readForwardReply(s); err != nil {
		return nil, nil, err
	}
	fullDeadline, _ := ctx.Deadline()
	if err := s.SetDeadline(fullDeadline); err != nil {
		return nil, nil, err
	}
	channel, err := n.noise.SecureOutbound(ctx, streamConn{s}, target)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, fmt.Errorf("%s: %w", handshakeTimeout, err)
		}
		return nil, nil, fmt.Errorf("forward Noise handshake: %w", err)
	}
	if err := s.SetDeadline(fullDeadline); err != nil {
		return nil, nil, err
	}
	success = true
	return encryptedStream{SecureConn: channel, stream: s, relays: len(path)}, release, nil
}

func readForwardReply(s network.Stream) error {
	var reply response
	if err := readHeader(s, &reply); err != nil {
		return err
	}
	if reply.Code != okCode {
		return sessionError(reply.Code)
	}
	return nil
}

func validForwardPath(r *registry.Registry, h forwardHeader, path []peer.ID) bool {
	if !r.HasPeer(h.Source) || !r.HasPeer(h.Target) || h.Source == h.Target || len(path) == 0 || len(path) > protocolMaxRelays {
		return false
	}
	for i, id := range path {
		if id == h.Source || (id == h.Target && i != len(path)-1) ||
			slices.Contains(path[:i], id) || !r.AllowsRelay(h.Class, id) {
			return false
		}
	}
	return true
}

func (n *Node) forwardStream(s network.Stream) {
	if !isDirect(s.Conn()) || !n.registry.Snapshot().IsRelay(n.host.ID()) {
		s.Reset()
		return
	}
	defer s.Close()
	if !n.forward.takePending() {
		s.SetDeadline(time.Now().Add(forwardHopTimeout))
		writeHeader(s, response{relayOverloaded})
		return
	}
	releasePending := sync.OnceFunc(n.forward.releasePending)
	defer releasePending()
	ctx, cancel := context.WithTimeout(n.ctx, setupTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if s.SetDeadline(deadline) != nil {
		s.Reset()
		return
	}
	var h forwardHeader
	if readHeader(s, &h) != nil || len(h.Past)+len(h.Hops) >= protocolMaxRelays {
		s.Reset()
		return
	}
	remote := s.Conn().RemotePeer()
	if len(h.Past) == 0 {
		h.Source = remote
	} else if h.Past[len(h.Past)-1] != remote || !n.registry.Snapshot().IsRelay(remote) {
		writeHeader(s, response{relayDenied})
		return
	}
	h.Past = append(h.Past, n.host.ID())
	path := slices.Concat(h.Past, h.Hops)
	if !validForwardPath(n.registry.Snapshot(), h, path) {
		writeHeader(s, response{relayDenied})
		return
	}
	slot := n.forward.takeSession(h.Source)
	if slot == nil {
		writeHeader(s, response{relayOverloaded})
		return
	}
	defer slot()
	if h.Target == n.host.ID() {
		n.acceptForward(ctx, s, h, releasePending)
		return
	}
	next, proto, unavailable := h.Target, protocol.ID(fwdInProtocol), targetNotConnected
	if len(h.Hops) != 0 {
		next, h.Hops = h.Hops[0], h.Hops[1:]
		proto, unavailable = fwdProtocol, nextNotConnected
	}
	conn := n.bestDirect(next)
	if conn == nil {
		writeHeader(s, response{unavailable})
		return
	}
	hopCtx, stop := context.WithTimeout(ctx, time.Duration(len(h.Hops)+2)*forwardHopTimeout)
	defer stop()
	out, err := openStream(hopCtx, conn, proto)
	if err != nil {
		writeHeader(s, response{unavailable})
		return
	}
	defer out.Close()
	release, err := n.registry.Admit(registry.Session{
		SourcePeer: h.Source, TargetPeer: h.Target, Path: path,
		Close: func() error { return errors.Join(s.Reset(), out.Reset()) },
	}, func(r *registry.Registry) error {
		if !validForwardPath(r, h, path) {
			return sessionError(relayDenied)
		}
		return nil
	})
	if err != nil {
		out.Reset()
		writeHeader(s, response{relayDenied})
		return
	}
	defer release()
	if err := writeHeader(out, h); err != nil {
		out.Reset()
		writeHeader(s, response{unavailable})
		return
	}
	if err := readForwardReply(out); err != nil {
		var code sessionError
		if !errors.As(err, &code) {
			code = sessionError(unavailable)
		}
		writeHeader(s, response{string(code)})
		return
	}
	if writeHeader(s, response{okCode}) != nil || s.SetDeadline(time.Time{}) != nil || out.SetDeadline(time.Time{}) != nil {
		s.Reset()
		out.Reset()
		return
	}
	releasePending()
	n.forward.relay(n.ctx, s, out)
}

func (n *Node) forwardInbound(s network.Stream) {
	if !isDirect(s.Conn()) || !n.registry.Snapshot().IsRelay(s.Conn().RemotePeer()) {
		s.Reset()
		return
	}
	defer s.Close()
	if !n.forward.takePending() {
		s.SetDeadline(time.Now().Add(forwardHopTimeout))
		writeHeader(s, response{relayOverloaded})
		return
	}
	releasePending := sync.OnceFunc(n.forward.releasePending)
	defer releasePending()
	ctx, cancel := context.WithTimeout(n.ctx, setupTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if s.SetDeadline(deadline) != nil {
		s.Reset()
		return
	}
	var h forwardHeader
	if readHeader(s, &h) != nil {
		s.Reset()
		return
	}
	if h.Target != n.host.ID() || len(h.Hops) != 0 || len(h.Past) == 0 ||
		h.Past[len(h.Past)-1] != s.Conn().RemotePeer() || !validForwardPath(n.registry.Snapshot(), h, h.Past) {
		writeHeader(s, response{relayDenied})
		return
	}
	n.acceptForward(ctx, s, h, releasePending)
}

func (n *Node) acceptForward(ctx context.Context, s network.Stream, h forwardHeader, releasePending func()) {
	if writeHeader(s, response{okCode}) != nil {
		releasePending()
		s.Reset()
		return
	}
	channel, err := n.noise.SecureInbound(ctx, streamConn{s}, h.Source)
	releasePending()
	if err != nil || channel.RemotePeer() != h.Source {
		s.Reset()
		return
	}
	deadline, _ := ctx.Deadline()
	if s.SetDeadline(deadline) != nil {
		s.Reset()
		return
	}
	stream := encryptedStream{SecureConn: channel, stream: s}
	var kind sessionKind
	if readHeader(stream, &kind) != nil {
		s.Reset()
		return
	}
	switch kind.Protocol {
	case tcpProtocol, serviceProtocol, statusProtocol, udpProtocol:
	case punchProtocol:
		n.servePunch(stream, channel.RemotePeer())
		return
	default:
		s.Reset()
		return
	}
	n.serveSession(stream, kind.Protocol, channel.RemotePeer(), h.Past, deadline, false)
}
