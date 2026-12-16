package mesh

import (
	"context"
	"errors"
	"fmt"
	"gomesh/internal/hostinfo"
	"log"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gomesh/internal/identity"
	"gomesh/internal/registry"
	"gomesh/internal/underlay"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/host/observedaddrs"
	"github.com/libp2p/go-libp2p/p2p/net/connmgr"
	"github.com/libp2p/go-libp2p/p2p/protocol/holepunch"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	ma "github.com/multiformats/go-multiaddr"
	ms "github.com/multiformats/go-multistream"
	"golang.org/x/sync/singleflight"
	"golang.org/x/sys/unix"
	"golang.org/x/time/rate"
)

func init() {
	observedaddrs.ActivationThresh = 1
}

type Node struct {
	keyLock         *os.File
	ownAddrs        hostAddrs // addresses assigned on this host (TUN sources, exit rules)
	outbound        bool      // StartOutbound: opens sessions, serves none
	dialOnly        *sync.Map // underlay.Gater.Only: peer.ID → the one transport dials to it may use
	directDone      chan struct{}
	observability   telemetry
	hostSampler     hostinfo.Sampler // host metrics for the metrics service (daemons only)
	noise           *noise.Transport
	forward         *forwardLimits
	ctx             context.Context
	cancel          context.CancelFunc
	maintenanceDone chan struct{}
	relayChanged    chan struct{}
	dials           singleflight.Group
	upgrades        singleflight.Group
	punchSlots      chan struct{}
	dialMu          sync.Mutex
	failedDials     map[peer.ID]time.Time
	host            host.Host
	registry        *registry.Store
	config          Config
}

// Start starts the node a daemon runs: it serves sessions to this node,
// forwards for others and, when the registry says so, runs a relay.
func Start(ctx context.Context, config Config) (*Node, error) {
	return start(ctx, config, false)
}

// StartOutbound starts a node that only opens sessions, for a one-shot CLI
// without a daemon (dial/rsh --nodaemon). It serves nothing: no protocol
// handlers for sessions or forwarding, and no relay service even if the
// registry marks this node as a relay.
func StartOutbound(ctx context.Context, config Config) (*Node, error) {
	return start(ctx, config, true)
}

func start(ctx context.Context, config Config, outbound bool) (n *Node, err error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	// One process per identity on this host: a second instance with the
	// same peer ID would make other nodes route its sessions to the wrong
	// process. Released when the node closes (or the process dies).
	keyLock, err := lockIdentity(config.Node.PrivateKey)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			keyLock.Close()
		}
	}()
	key, err := identity.Load(config.Node.PrivateKey)
	if err != nil {
		return nil, err
	}
	id, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return nil, err
	}
	store, err := registry.Open(ctx, config.Registry.Source, config.Registry.Cache, id, registry.WithIdentity(key))
	if err != nil {
		return nil, err
	}
	_, self := store.Self()
	transport, err := noise.New(noise.ID, key, nil)
	if err != nil {
		return nil, err
	}
	listen := directListeners(self)
	var dialOnly sync.Map
	cm, err := connmgr.NewConnManager(64, 96)
	if err != nil {
		return nil, err
	}
	h, err := libp2p.New(
		libp2p.Identity(key), libp2p.ConnectionGater(underlay.Gater{Store: store, Self: id, Only: &dialOnly}),
		libp2p.Transport(tcp.NewTCPTransport), libp2p.Transport(libp2pquic.NewTransport),
		libp2p.ConnectionManager(cm), libp2p.EnableRelay(),
		libp2p.EnableHolePunching(holepunch.DirectDialTimeout(directDialTimeout)),
		libp2p.ListenAddrs(listen...),
	)
	if err != nil {
		cm.Close()
		return nil, err
	}
	lifetime, cancel := context.WithCancel(ctx)
	n = &Node{
		keyLock: keyLock, outbound: outbound, dialOnly: &dialOnly,
		host: h, noise: transport, forward: newForwardLimits(config.RelayService.Limits), registry: store, config: config, ctx: lifetime, cancel: cancel,
		maintenanceDone: make(chan struct{}), directDone: make(chan struct{}), relayChanged: make(chan struct{}, 1),
		failedDials: make(map[peer.ID]time.Time), punchSlots: make(chan struct{}, punchParallel),
	}
	n.observability.services = make(map[string]*atomic.Int64, len(config.Services))
	for _, service := range config.Services {
		n.observability.services[service.Name] = new(atomic.Int64)
	}
	n.observability.statusRate = rate.NewLimiter(32, 64)
	if !outbound {
		h.SetStreamHandler(tcpProtocol, func(s network.Stream) { n.handle(s, tcpProtocol) })
		h.SetStreamHandler(serviceProtocol, func(s network.Stream) { n.handle(s, serviceProtocol) })
		h.SetStreamHandler(statusProtocol, func(s network.Stream) { n.handle(s, statusProtocol) })
		h.SetStreamHandler(udpProtocol, func(s network.Stream) { n.handle(s, udpProtocol) })
		h.SetStreamHandler(fwdProtocol, n.forwardStream)
		h.SetStreamHandler(fwdInProtocol, n.forwardInbound)
	}
	go n.maintain()
	go n.maintainDirect()
	if !outbound {
		go n.hostSampler.Run(lifetime)
	}
	return n, nil
}

func directListeners(self registry.Node) []ma.Multiaddr {
	listen := make([]ma.Multiaddr, 0, len(self.Endpoints))
	for _, endpoint := range self.Endpoints {
		addr, _ := peer.SplitAddr(ma.StringCast(endpoint))
		if len(addr) < 2 {
			continue
		}
		var bind string
		switch addr[0].Protocol().Code {
		case ma.P_IP4, ma.P_DNS, ma.P_DNS4:
			bind = "/ip4/0.0.0.0"
		case ma.P_IP6, ma.P_DNS6:
			bind = "/ip6/::"
		default:
			continue
		}
		address := append(ma.StringCast(bind), addr[1:]...)
		if !slices.ContainsFunc(listen, address.Equal) {
			listen = append(listen, address)
		}
	}
	if len(listen) == 0 {
		return []ma.Multiaddr{ma.StringCast("/ip4/0.0.0.0/tcp/0"), ma.StringCast("/ip4/0.0.0.0/udp/0/quic-v1")}
	}
	return listen
}

func (n *Node) Close() error {
	n.cancel()
	<-n.maintenanceDone
	<-n.directDone
	err := n.host.Close()
	n.keyLock.Close()
	return err
}

// lockIdentity takes an exclusive lock on the identity key file, so two
// gomesh processes on this host never run with the same key.
func lockIdentity(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("identity key %s is in use by another gomesh process on this host (a running daemon?)", path)
		}
		return nil, fmt.Errorf("lock identity key %s: %w", path, err)
	}
	return f, nil
}

func (n *Node) Refresh(ctx context.Context) error {
	before := n.registry.Snapshot()
	err := n.registry.Refresh(ctx, n.host.Network().ClosePeer)
	if n.registry.Snapshot() != before {
		n.dialMu.Lock()
		clear(n.failedDials)
		n.dialMu.Unlock()
		n.observability.discoveryMu.Lock()
		n.observability.walk = nil
		clear(n.observability.goodPaths)
		n.observability.discoveryMu.Unlock()
		select {
		case n.relayChanged <- struct{}{}:
		default:
		}
	}
	return err
}

func (n *Node) open(ctx context.Context, alias string, req request) (sessionStream, func(), error) {
	return n.openSession(ctx, alias, req, n.config.CLI.Policy.AllowFwd, true)
}

// openSession opens a session to alias. local says the client is on this
// host (frontend.local); it only matters for a session to this node itself.
func (n *Node) openSession(ctx context.Context, alias string, req request, class string, local bool) (sessionStream, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	target, found := n.registry.Snapshot().Node(alias)
	if !found {
		return nil, nil, fmt.Errorf("unknown node %q", alias)
	}
	id, _ := peer.Decode(target.PeerID)
	proto := protocol.ID(tcpProtocol)
	switch {
	case req.Service == "status":
		proto = statusProtocol
	case req.Service != "":
		proto = serviceProtocol
	case req.UDP:
		proto = udpProtocol
	}
	var stream sessionStream
	var release func()
	var err error
	if id == n.host.ID() {
		stream, err = n.openSelf(proto, local)
		if err != nil {
			return nil, nil, err
		}
		release = func() {}
	} else if class != "" && n.bestDirect(id) == nil && n.directFailed(id) {
		// A direct attempt already failed: don't make every session wait for
		// another one. Go straight to fwd and retry direct in the background.
		n.startUpgrade(id, false)
		err = errors.New("direct connection failed recently")
	} else {
		var direct network.Stream
		direct, err = n.openDirect(ctx, alias, id, proto, class != "")
		if err == nil {
			stream = direct
			release, err = n.registry.Admit(registry.Session{
				SourcePeer: n.host.ID(), TargetPeer: id, Close: stream.Reset,
			}, nil)
			if err != nil {
				stream.Reset()
				return nil, nil, err
			}
		} else if class != "" && n.bestDirect(id) == nil {
			// Dial and DCUtR just failed: punch through the forwarding path
			// in the background, so later sessions can go direct.
			n.startUpgrade(id, true)
		}
	}
	if stream == nil {
		// Path setup failed (no direct connection, or a stale one that could
		// not open a stream): try the forwarding path if policy allows it.
		if class == "" {
			return nil, nil, err
		}
		stream, release, err = n.openForward(ctx, id, class, proto)
		if err != nil {
			return nil, nil, err
		}
	}
	success := false
	defer func() {
		if !success {
			stream.Reset()
			release()
		}
	}()
	if err := writeHeader(stream, req); err != nil {
		return nil, nil, err
	}
	var reply response
	if err := readHeader(stream, &reply); err != nil {
		return nil, nil, err
	}
	if reply.Code != okCode {
		return nil, nil, sessionError(reply.Code)
	}
	if err := stream.SetDeadline(time.Time{}); err != nil {
		return nil, nil, err
	}
	success = true
	switch s := stream.(type) {
	case network.Stream, selfStream:
		n.observability.routes[0].Add(1)
	case encryptedStream:
		n.observability.routes[s.relays].Add(1)
	}
	return stream, release, nil
}

// directStreamTimeout bounds opening a stream on an existing direct
// connection when a forwarding path is available as a fallback, so a stale
// connection cannot use up the whole setup deadline.
const directStreamTimeout = 3 * time.Second

func (n *Node) openDirect(ctx context.Context, alias string, id peer.ID, proto protocol.ID, canFallback bool) (network.Stream, error) {
	conn, err := n.direct(ctx, alias, id)
	if err != nil {
		return nil, err
	}
	if !canFallback {
		return openStream(ctx, conn, proto)
	}
	attempt, cancel := context.WithTimeout(ctx, directStreamTimeout)
	defer cancel()
	stream, err := openStream(attempt, conn, proto)
	if err != nil {
		return nil, err
	}
	// openStream set the shortened deadline; restore the full setup deadline.
	deadline, _ := ctx.Deadline()
	if err := stream.SetDeadline(deadline); err != nil {
		stream.Reset()
		return nil, err
	}
	return stream, nil
}

func openStream(ctx context.Context, conn network.Conn, proto protocol.ID) (network.Stream, error) {
	stream, err := conn.NewStream(ctx)
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	if err = stream.SetDeadline(deadline); err == nil {
		err = ms.SelectProtoOrFail(proto, stream)
	}
	if err == nil {
		err = stream.SetProtocol(proto)
	}
	if err != nil {
		stream.Reset()
		return nil, err
	}
	return stream, nil
}

type sessionError string

func (e sessionError) Error() string { return string(e) }

func (n *Node) handle(s network.Stream, proto protocol.ID) {
	if !isDirect(s.Conn()) {
		s.Reset()
		return
	}
	defer s.Close()
	deadline := time.Now().Add(setupTimeout)
	if s.SetDeadline(deadline) != nil {
		s.Reset()
		return
	}
	n.serveSession(s, proto, s.Conn().RemotePeer(), nil, deadline, false)
}

func (n *Node) serveSession(s sessionStream, proto protocol.ID, id peer.ID, path []peer.ID, deadline time.Time, local bool) {
	var req request
	if err := readHeader(s, &req); err != nil ||
		(proto == tcpProtocol && (req.Port == 0 || req.Service != "" || req.Host != "")) ||
		(proto == serviceProtocol && (req.Service == "" || req.UDP || (req.Host == "") != (req.Port == 0))) ||
		(proto != serviceProtocol && req.Host != "") ||
		(proto == statusProtocol && (req.Port != 0 || req.Service != "status" || req.UDP)) ||
		(proto == udpProtocol && (req.Port != 0 || req.Service != "" || !req.UDP)) ||
		(proto == tcpProtocol && req.UDP) {
		s.Reset()
		return
	}
	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	var sourceAlias string
	var sourceNode registry.Node
	release, err := n.registry.Admit(registry.Session{
		SourcePeer: id, TargetPeer: n.host.ID(), Path: path,
		Close: func() error { cancel(); return s.Reset() },
	}, func(r *registry.Registry) error {
		alias, _ := r.Alias(id)
		node, _ := r.Node(alias)
		sourceAlias, sourceNode = alias, node
		if !n.config.allowsSession(alias, node, req, local) {
			return sessionError(deniedCode)
		}
		return nil
	})
	if err != nil {
		writeHeader(s, response{deniedCode})
		return
	}
	defer release()
	if proto == statusProtocol {
		n.serveReport(s, n.status())
		return
	}
	if proto == serviceProtocol && req.Service == metricsService {
		if req.Host != "" {
			writeHeader(s, response{noServiceCode})
			return
		}
		n.serveReport(s, n.metrics())
		return
	}
	if proto == udpProtocol {
		n.serveUDP(ctx, s, sourceAlias, sourceNode, local)
		return
	}
	var backend duplex
	if proto == tcpProtocol {
		dialCtx, stop := context.WithDeadline(ctx, deadline)
		dialer := net.Dialer{}
		var conn net.Conn
		for _, ip := range []string{"127.0.0.1", "::1"} {
			conn, err = dialer.DialContext(dialCtx, "tcp", net.JoinHostPort(ip, strconv.Itoa(int(req.Port))))
			if err == nil {
				backend = conn.(*net.TCPConn)
				break
			}
		}
		stop()
	} else {
		service, found := n.config.service(req.Service)
		if !found || (service.Type == "exit") != (req.Host != "") {
			writeHeader(s, response{noServiceCode})
			return
		}
		if service.Type == "exit" {
			backend, err = n.dialExit(ctx, deadline, service, req.Host, req.Port)
		} else {
			backend, err = startProcess(ctx, service.Command, os.Stderr)
		}
	}
	if err != nil {
		log.Printf("backend for %s: %v", id, err)
		code := refusedCode
		switch {
		case errors.Is(err, errExitDestination):
			code = deniedCode
		case req.Host != "" && !errors.Is(err, syscall.ECONNREFUSED):
			code = unreachableCode
		}
		writeHeader(s, response{code})
		return
	}
	defer backend.Close()
	if proto == serviceProtocol {
		active := n.observability.services[req.Service]
		active.Add(1)
		defer active.Add(-1)
	}
	stopAbort := context.AfterFunc(ctx, func() { backend.Close() })
	defer stopAbort()
	if writeHeader(s, response{okCode}) != nil || s.SetDeadline(time.Time{}) != nil {
		cancel()
		s.Reset()
		return
	}
	bridge(s, backend, func() { cancel(); s.Reset(); backend.Close() })
}
