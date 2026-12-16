package mesh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/xjasonlyu/tun2socks/v2/core"
	"github.com/xjasonlyu/tun2socks/v2/core/adapter"
	"github.com/xjasonlyu/tun2socks/v2/core/device/tun"
	"github.com/xjasonlyu/tun2socks/v2/core/option"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// The tun listener: root provisions a persistent TUN device owned by the
// daemon's user, with <prefix>::/128 and a route for the overlay /64.
// Only /128: as a /64 the kernel would also add a subnet-router anycast
// entry for <prefix>:: on hosts that forward IPv6.
// The daemon attaches to it without capabilities and terminates the
// traffic in a userspace TCP/IP stack (gVisor, through tun2socks's core).
// Each TCP connection and each UDP flow becomes a session to the node
// that owns the destination address, under this listener's policy, just
// like a SOCKS5 CONNECT or UDP ASSOCIATE.
// Only flows from this host's own addresses are taken (see fromHost).

// checkTUN makes sure device was provisioned for this mesh: it must carry
// the prefix's first address (::), so a device set up for another prefix is caught at
// startup instead of silently routing nothing.
func (n *Node) checkTUN(device string) error {
	iface, err := net.InterfaceByName(device)
	if err != nil {
		return fmt.Errorf("tun device %s: %w (not provisioned?)", device, err)
	}
	want := n.registry.Snapshot().Prefix().Masked().Addr()
	addrs, err := iface.Addrs()
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if prefix, err := netip.ParsePrefix(a.String()); err == nil && prefix.Addr() == want {
			return nil
		}
	}
	return fmt.Errorf("tun device %s lacks %s (provisioned for another overlay prefix?)", device, want)
}

func (n *Node) serveTUN(ctx context.Context, config Listener, f *frontend) error {
	if err := n.checkTUN(config.Device); err != nil {
		return err
	}
	// MTU 0 keeps the provisioned MTU: setting it needs CAP_NET_ADMIN.
	dev, err := tun.Open(config.Device, 0)
	if err != nil {
		return fmt.Errorf("attach to %s: %w (is it owned by this user?)", config.Device, err)
	}
	defer dev.Close()
	h := &tunHandler{n: n, ctx: ctx, policy: config.Policy, f: f}
	link := &tunLink{LinkEndpoint: dev}
	s, err := core.CreateStack(&core.Config{
		LinkEndpoint:     link,
		TransportHandler: h,
		Options: []option.Option{func(s *stack.Stack) error {
			link.install = func() {
				s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(s, 0, 2<<10, h.tcp).HandlePacket)
			}
			return nil
		}},
	})
	if err != nil {
		return err
	}
	defer func() { s.Close(); s.Wait() }()
	// The device's reader stops when its fd fails, as when the device is
	// deleted or recreated by the root unit. Fail then, so the daemon exits
	// and its service manager restarts it on the new device.
	dead := make(chan struct{})
	go func() { dev.Wait(); close(dead) }()
	select {
	case <-ctx.Done():
		return nil
	case <-dead:
		return fmt.Errorf("tun device %s stopped delivering packets (deleted or recreated?)", config.Device)
	}
}

// tunLink is the TUN device with one change: when the stack attaches to
// it, it first puts in our own TCP forwarder in place of tun2socks's.
// tun2socks completes the handshake before handing over a connection, so a
// refused session would look like a connect followed by EOF; ours opens the
// session first and answers the SYN with a reset when it can't. The stack
// only allows replacing handlers before packets flow, and attaching the
// device is the last step before they do.
type tunLink struct {
	stack.LinkEndpoint
	install func()
}

func (l *tunLink) Attach(dispatcher stack.NetworkDispatcher) {
	if dispatcher != nil && l.install != nil {
		l.install()
		l.install = nil
	}
	l.LinkEndpoint.Attach(dispatcher)
}

type tunHandler struct {
	n      *Node
	ctx    context.Context
	policy ListenerPolicy
	f      *frontend
	host   hostAddrs
}

// target maps a destination address to the node that owns it.
func (h *tunHandler) target(local tcpip.Address) (string, bool) {
	dst, ok := netip.AddrFromSlice(local.AsSlice())
	if !ok {
		return "", false
	}
	return h.n.registry.Snapshot().Resolve(dst.Unmap().String())
}

// fromHost reports whether a flow's source is an address of this host.
// The overlay route points at the device for the whole host, so on a host
// that forwards IPv6, other machines could send through it and act as
// this node. Only traffic this host originates is taken (frontend.local).
func (h *tunHandler) fromHost(remote tcpip.Address) bool {
	src, ok := netip.AddrFromSlice(remote.AsSlice())
	return ok && h.host.has(src.Unmap())
}

// HandleTCP is never called: tunLink installs tcp in place of the
// tun2socks forwarder that would call it.
func (h *tunHandler) HandleTCP(conn adapter.TCPConn) { conn.Close() }

// tcp opens the session before completing the handshake, so a client that
// can't be served sees its connection refused (a reset answering its SYN).
// Retransmitted SYNs are ignored meanwhile.
func (h *tunHandler) tcp(r *tcp.ForwarderRequest) {
	id := r.ID()
	if !h.fromHost(id.RemoteAddress) {
		r.Complete(false) // drop silently, as a filtered address would
		return
	}
	alias, found := h.target(id.LocalAddress)
	if !found {
		r.Complete(true)
		return
	}
	release, ok := h.f.acquire()
	if !ok {
		r.Complete(true)
		return
	}
	defer release()
	stream, done, err := h.n.openSession(h.ctx, alias, request{Port: id.LocalPort}, h.policy.AllowFwd, true)
	if err != nil {
		r.Complete(true)
		return
	}
	defer done()
	var queue waiter.Queue
	ep, tcpErr := r.CreateEndpoint(&queue)
	r.Complete(tcpErr != nil)
	if tcpErr != nil {
		stream.Reset()
		return
	}
	ep.SocketOptions().SetKeepAlive(true)
	idle, interval := tcpip.KeepaliveIdleOption(time.Minute), tcpip.KeepaliveIntervalOption(30*time.Second)
	ep.SetSockOpt(&idle)
	ep.SetSockOpt(&interval)
	ep.SetSockOptInt(tcpip.KeepaliveCountOption, 9)
	client := gonet.NewTCPConn(&queue, ep)
	defer client.Close()
	h.f.pipe(h.ctx, client, stream)
}

func (h *tunHandler) HandleUDP(conn adapter.UDPConn) { go h.udp(conn) }

// udp carries one UDP flow (client address and port ↔ destination address
// and port) as one UDP session. Only datagrams from the destination port
// come back, as a connected socket on the client side expects.
func (h *tunHandler) udp(conn adapter.UDPConn) {
	defer conn.Close()
	id := conn.ID()
	port := id.LocalPort
	alias, ok := h.target(id.LocalAddress)
	if !ok || port == 0 || !h.fromHost(id.RemoteAddress) {
		return
	}
	release, ok := h.f.acquire()
	if !ok {
		return
	}
	defer release()
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	stream, done, err := h.n.openSession(ctx, alias, request{UDP: true}, h.policy.AllowFwd, true)
	if err != nil {
		return
	}
	defer done()
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close(); stream.Reset() })
	defer stop()
	touch := watchIdle(ctx, udpIdle, cancel)
	go func() {
		defer cancel()
		for {
			from, data, err := readDatagram(stream)
			if err != nil {
				return
			}
			if from != port {
				continue
			}
			if paceDatagram(ctx, h.f.limit[1], len(data)) != nil {
				return
			}
			if _, err := conn.Write(data); err != nil {
				return
			}
			touch()
		}
	}()
	buf := make([]byte, maxDatagram)
	for {
		count, err := conn.Read(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				stream.Reset()
			}
			return
		}
		touch()
		if paceDatagram(ctx, h.f.limit[0], count) != nil {
			return
		}
		if stream.SetWriteDeadline(time.Now().Add(setupTimeout)) != nil || writeDatagram(stream, port, buf[:count]) != nil {
			stream.Reset()
			return
		}
		stream.SetWriteDeadline(time.Time{})
	}
}

// hostAddrs is the set of addresses assigned on this host. A miss re-reads
// it, at most once a second, so a newly added address is seen and a removed
// one is forgotten at the next miss.
type hostAddrs struct {
	mu      sync.Mutex
	set     map[netip.Addr]bool
	checked time.Time
}

func (a *hostAddrs) has(addr netip.Addr) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.set[addr] {
		return true
	}
	if time.Since(a.checked) < time.Second {
		return false
	}
	a.checked = time.Now()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	a.set = make(map[netip.Addr]bool, len(addrs))
	for _, assigned := range addrs {
		if prefix, err := netip.ParsePrefix(assigned.String()); err == nil {
			a.set[prefix.Addr().Unmap()] = true
		}
	}
	return a.set[addr]
}
