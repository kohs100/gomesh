package mesh

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gomesh/internal/registry"

	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	maxDatagram = 65507
	maxUDPPorts = 64
	udpIdle     = 2 * time.Minute
)

func readDatagram(r io.Reader) (uint16, []byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	size, port := int(binary.BigEndian.Uint16(header[:2])), binary.BigEndian.Uint16(header[2:])
	if size > maxDatagram || port == 0 {
		return 0, nil, errors.New("invalid UDP frame")
	}
	data := make([]byte, size)
	_, err := io.ReadFull(r, data)
	return port, data, err
}

func writeDatagram(w io.Writer, port uint16, data []byte) error {
	if len(data) > maxDatagram || port == 0 {
		return errors.New("invalid UDP payload")
	}
	frame := make([]byte, 4+len(data))
	binary.BigEndian.PutUint16(frame[:2], uint16(len(data)))
	binary.BigEndian.PutUint16(frame[2:4], port)
	copy(frame[4:], data)
	_, err := w.Write(frame)
	return err
}

// watchIdle calls expire once no activity has been reported through the
// returned touch function for idle. It stops when ctx ends.
func watchIdle(ctx context.Context, idle time.Duration, expire func()) (touch func()) {
	var last atomic.Int64
	touch = func() { last.Store(time.Now().UnixNano()) }
	touch()
	go func() {
		timer := time.NewTimer(idle)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			left := idle - time.Since(time.Unix(0, last.Load()))
			if left <= 0 {
				expire()
				return
			}
			timer.Reset(left)
		}
	}()
	return touch
}

// udpBackend sends a port's datagrams to 127.0.0.1 and switches to ::1 (and
// back) when the active address answers with ICMP port-unreachable, matching
// the loopback fallback of TCP sessions.
type udpBackend struct {
	conns  []*net.UDPConn
	active atomic.Int32
}

func dialUDPBackend(port uint16) (*udpBackend, error) {
	b := &udpBackend{}
	var first error
	for _, ip := range []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback} {
		conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: ip, Port: int(port)})
		if err != nil {
			first = cmp.Or(first, err)
			continue
		}
		b.conns = append(b.conns, conn)
	}
	if len(b.conns) == 0 {
		return nil, first
	}
	return b, nil
}

func (b *udpBackend) write(data []byte) {
	_, _ = b.conns[b.active.Load()].Write(data)
}

func (b *udpBackend) refused(i int) {
	if len(b.conns) > 1 {
		b.active.CompareAndSwap(int32(i), int32(1-i))
	}
}

func (b *udpBackend) close() {
	for _, conn := range b.conns {
		conn.Close()
	}
}

func (n *Node) serveUDP(parent context.Context, s sessionStream, alias string, source registry.Node, local bool) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { s.Reset() })
	defer stop()
	if writeHeader(s, response{okCode}) != nil || s.SetDeadline(time.Time{}) != nil {
		return
	}
	// Traffic in either direction keeps the session alive.
	touch := watchIdle(ctx, udpIdle, cancel)
	var writes sync.Mutex
	var readers sync.WaitGroup
	backends := make(map[uint16]*udpBackend)
	defer func() {
		for _, backend := range backends {
			backend.close()
		}
		s.SetDeadline(time.Now())
		readers.Wait()
	}()
	for {
		port, data, err := readDatagram(s)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				s.Reset()
			}
			return
		}
		touch()
		if !n.config.allows(alias, source, request{Port: port, UDP: true}, local) {
			continue
		}
		backend := backends[port]
		if backend == nil {
			if len(backends) >= maxUDPPorts {
				continue
			}
			backend, err = dialUDPBackend(port)
			if err != nil {
				continue
			}
			backends[port] = backend
			for i, conn := range backend.conns {
				readers.Go(func() {
					buf := make([]byte, maxDatagram)
					for {
						count, err := conn.Read(buf)
						if err != nil {
							if errors.Is(err, net.ErrClosed) {
								return
							}
							// A connected UDP socket may see ICMP port-unreachable.
							if errors.Is(err, syscall.ECONNREFUSED) {
								backend.refused(i)
							}
							select {
							case <-ctx.Done():
								return
							case <-time.After(20 * time.Millisecond):
							}
							continue
						}
						writes.Lock()
						err = writeDatagram(s, port, buf[:count])
						writes.Unlock()
						if err != nil {
							s.Reset()
							return
						}
						touch()
					}
				})
			}
		}
		backend.write(data)
	}
}

func udpPeerKey(r *registry.Registry, alias string) peer.ID {
	node, _ := r.Node(alias)
	id, _ := peer.Decode(node.PeerID)
	return id
}
