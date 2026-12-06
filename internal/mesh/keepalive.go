package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/p2p/protocol/ping"
	ma "github.com/multiformats/go-multiaddr"
)

const (
	directIdleTimeout     = 5 * time.Minute
	quicHeartbeatInterval = 10 * time.Second
)

func (n *Node) maintainDirect() {
	defer close(n.directDone)
	ticker := time.NewTicker(quicHeartbeatInterval)
	defer ticker.Stop()
	idle := make(map[string]time.Time)
	for {
		select {
		case <-n.ctx.Done():
			return
		case now := <-ticker.C:
			next := make(map[string]time.Time)
			r := n.registry.Snapshot()
			var heartbeats sync.WaitGroup
			for _, conn := range n.host.Network().Conns() {
				if conn.IsClosed() || !isDirect(conn) {
					continue
				}
				if !r.IsRelay(n.host.ID()) && !r.IsRelay(conn.RemotePeer()) && len(conn.GetStreams()) == 0 {
					since := idle[conn.ID()]
					if since.IsZero() {
						since = now
					}
					if now.Sub(since) >= directIdleTimeout && len(conn.GetStreams()) == 0 {
						conn.Close()
						continue
					}
					next[conn.ID()] = since
				}
				if hasProtocol(conn.RemoteMultiaddr(), ma.P_QUIC_V1) {
					heartbeats.Go(func() { heartbeat(n.ctx, conn) })
				}
			}
			heartbeats.Wait()
			idle = next
		}
	}
}

func heartbeat(parent context.Context, conn network.Conn) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	s, err := openStream(ctx, conn, ping.ID)
	if err != nil {
		return
	}
	defer s.Close()
	var nonce, echo [ping.PingSize]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return
	}
	if _, err := s.Write(nonce[:]); err != nil {
		s.Reset()
		return
	}
	if _, err := io.ReadFull(s, echo[:]); err != nil || !bytes.Equal(nonce[:], echo[:]) {
		s.Reset()
	}
}
