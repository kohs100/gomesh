package mesh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"syscall"
	"time"
)

// errExitDestination: the exit service's destination rules refuse the
// address. Answered as DENIED (SOCKS 0x02, not allowed by ruleset).
var errExitDestination = errors.New("destination not allowed by the exit service")

var (
	cgnat     = netip.MustParsePrefix("100.64.0.0/10") // shared address space (tailscale etc.)
	thisNet   = netip.MustParsePrefix("0.0.0.0/8")     // "this network": 0.0.0.0 reaches this host
	nat64     = netip.MustParsePrefix("64:ff9b::/96")  // well-known NAT64: the IPv4 inside counts
	broadcast = netip.MustParseAddr("255.255.255.255")
)

// exitCheck decides whether an exit service may connect to addr. By
// default an exit reaches the internet only:
//   - local (allow_local): this host itself. Loopback, 0.0.0.0/8 and the
//     unspecified address, any address assigned on this host, and link-local
//     addresses, which include cloud metadata services (169.254.169.254)
//   - private (allow_private): networks this host sits on. RFC 1918,
//     100.64.0.0/10 and IPv6 ULA (fc00::/7)
//   - never: the mesh overlay prefix (through this node's TUN that would
//     be a session in this node's name), multicast and broadcast
//
// Well-known NAT64 addresses are judged by the IPv4 address inside.
func (n *Node) exitCheck(service Service, addr netip.Addr) error {
	addr = addr.Unmap()
	if nat64.Contains(addr) {
		b := addr.As16()
		addr = netip.AddrFrom4([4]byte(b[12:]))
	}
	switch {
	case n.registry.Snapshot().Prefix().Contains(addr):
		return fmt.Errorf("%w: %s is in the mesh overlay", errExitDestination, addr)
	case addr.IsMulticast(), addr == broadcast:
		return fmt.Errorf("%w: %s is multicast or broadcast", errExitDestination, addr)
	case addr.IsLoopback(), addr.IsUnspecified(), thisNet.Contains(addr),
		addr.IsLinkLocalUnicast(), n.ownAddrs.has(addr):
		if !service.AllowLocal {
			return fmt.Errorf("%w: %s is this host (allow_local)", errExitDestination, addr)
		}
	case addr.IsPrivate(), cgnat.Contains(addr):
		if !service.AllowPrivate {
			return fmt.Errorf("%w: %s is a private address (allow_private)", errExitDestination, addr)
		}
	}
	return nil
}

// dialExit connects an exit service session to host:port from this node's
// own network, resolving names here. Each address the dialer tries is
// checked after resolution, so a name can't point an exit somewhere its
// rules refuse.
func (n *Node) dialExit(ctx context.Context, deadline time.Time, service Service, host string, port uint16) (duplex, error) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	dialer := net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
		target, err := netip.ParseAddrPort(address)
		if err != nil {
			return err
		}
		return n.exitCheck(service, target.Addr())
	}}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err != nil {
		return nil, err
	}
	return conn.(*net.TCPConn), nil
}
