package underlay

import (
	"net/netip"
	"sync"

	"gomesh/internal/registry"

	"github.com/libp2p/go-libp2p/core/connmgr"
	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

type Gater struct {
	Store *registry.Store
	Self  peer.ID // this node: underlay rules match its tags
	// Only, if set, maps a peer.ID to a multiaddr protocol code: while an
	// entry exists, dials to that peer use only addresses with it. The
	// swarm dials every address it knows for a peer, so this is how one
	// dial keeps to one transport.
	Only *sync.Map
}

var _ connmgr.ConnectionGater = Gater{}

func (g Gater) InterceptPeerDial(id peer.ID) bool {
	return g.Store.Snapshot().HasPeer(id)
}

func (g Gater) InterceptAddrDial(id peer.ID, addr ma.Multiaddr) bool {
	if g.Only != nil {
		if code, ok := g.Only.Load(id); ok {
			if _, err := addr.ValueForProtocol(code.(int)); err != nil {
				return false
			}
		}
	}
	return g.allowPeer(id, addr)
}

func (g Gater) InterceptAccept(conn network.ConnMultiaddrs) bool {
	return g.allowAddr(g.Store.Snapshot(), conn.RemoteMultiaddr())
}

func (g Gater) InterceptSecured(_ network.Direction, id peer.ID, conn network.ConnMultiaddrs) bool {
	return g.allowPeer(id, conn.RemoteMultiaddr())
}

func (g Gater) InterceptUpgraded(conn network.Conn) (bool, control.DisconnectReason) {
	return g.allowPeer(conn.RemotePeer(), conn.RemoteMultiaddr()), 0
}

func (g Gater) allowPeer(id peer.ID, addr ma.Multiaddr) bool {
	r := g.Store.Snapshot()
	return r.HasPeer(id) && g.allowAddr(r, addr)
}

func (g Gater) allowAddr(r *registry.Registry, addr ma.Multiaddr) bool {
	for i, component := range addr {
		if component.Protocol().Code != ma.P_CIRCUIT {
			continue
		}
		// The physical connection to this relay has its own underlay checks.
		if i == 0 || addr[i-1].Protocol().Code != ma.P_P2P {
			return false
		}
		id, err := peer.Decode(addr[i-1].Value())
		return err == nil && r.IsRelay(id)
	}
	ip, err := manet.ToIP(addr)
	if err != nil {
		return false
	}
	remote, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	for _, code := range []int{ma.P_WS, ma.P_WSS, ma.P_WEBTRANSPORT, ma.P_WEBRTC_DIRECT} {
		if _, err := addr.ValueForProtocol(code); err == nil {
			return false
		}
	}
	self, _ := r.Alias(g.Self)
	if _, err := addr.ValueForProtocol(ma.P_QUIC_V1); err == nil {
		return r.AllowsTransport(self, remote, "quic")
	}
	if _, err := addr.ValueForProtocol(ma.P_TCP); err == nil {
		return r.AllowsTransport(self, remote, "tcp")
	}
	return false
}
