package mesh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/xjasonlyu/tun2socks/v2/core"
	"github.com/xjasonlyu/tun2socks/v2/core/adapter"
	"github.com/xjasonlyu/tun2socks/v2/core/device/tun"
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
	stack, err := core.CreateStack(&core.Config{
		LinkEndpoint:     dev,
		TransportHandler: &tunHandler{n: n, ctx: ctx, policy: config.Policy, f: f},
	})
	if err != nil {
		return err
	}
	<-ctx.Done()
	stack.Close()
	stack.Wait()
	return nil
}

type tunHandler struct {
	n      *Node
	ctx    context.Context
	policy ListenerPolicy
	f      *frontend
}

// target maps a destination address to the node that owns it.
func (h *tunHandler) target(local []byte) (string, bool) {
	dst, ok := netip.AddrFromSlice(local)
	if !ok {
		return "", false
	}
	return h.n.registry.Snapshot().Resolve(dst.Unmap().String())
}

// The stack has already completed the TCP handshake with the client when
// this runs; if no session can be opened, the connection is reset.
func (h *tunHandler) HandleTCP(conn adapter.TCPConn) { go h.tcp(conn) }

func (h *tunHandler) tcp(conn adapter.TCPConn) {
	defer conn.Close()
	// The stack's connections are gonet.TCPConn, which can half-close.
	client, ok := conn.(duplex)
	id := conn.ID()
	alias, found := h.target(id.LocalAddress.AsSlice())
	if !ok || !found {
		return
	}
	release, ok := h.f.acquire()
	if !ok {
		return
	}
	defer release()
	stream, done, err := h.n.openSession(h.ctx, alias, request{Port: id.LocalPort}, h.policy.AllowFwd)
	if err != nil {
		return
	}
	defer done()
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
	alias, ok := h.target(id.LocalAddress.AsSlice())
	if !ok || port == 0 {
		return
	}
	release, ok := h.f.acquire()
	if !ok {
		return
	}
	defer release()
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	stream, done, err := h.n.openSession(ctx, alias, request{UDP: true}, h.policy.AllowFwd)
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
