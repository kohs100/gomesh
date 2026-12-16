package mesh

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

const socksVersion = 5
const socksConnect = 1
const socksAssociate = 3

type authFailures struct {
	until time.Time
	count int
}

type socksAuth struct {
	keys     map[[32]byte][32]byte
	mu       sync.Mutex
	failures map[netip.Addr]authFailures
}

const maxAuthFailures = 4096

// failureKey groups IPv6 clients by /64, since one host usually controls a
// whole /64 and could otherwise rotate addresses freely.
func failureKey(ip netip.Addr) netip.Addr {
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	return ip
}

func loadSocksAuth(path string) (*socksAuth, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 1<<20 {
		return nil, errors.New("credentials must be a regular 0600 file up to 1 MiB")
	}
	auth := &socksAuth{keys: make(map[[32]byte][32]byte), failures: make(map[netip.Addr]authFailures)}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		user, password, ok := strings.Cut(line, ":")
		if !ok || len(user) == 0 || len(user) > 255 || len(password) == 0 || len(password) > 255 {
			return nil, errors.New("credentials require username:password per line")
		}
		key := sha256.Sum256([]byte(user))
		if _, exists := auth.keys[key]; exists {
			return nil, errors.New("duplicate SOCKS username")
		}
		auth.keys[key] = sha256.Sum256([]byte(password))
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(auth.keys) == 0 {
		return nil, errors.New("SOCKS credentials file is empty")
	}
	return auth, nil
}

func (a *socksAuth) check(ip netip.Addr, username, password []byte) bool {
	expected, ok := a.keys[sha256.Sum256(username)]
	actual := sha256.Sum256(password)
	match := subtle.ConstantTimeCompare(expected[:], actual[:]) == 1 && ok
	ip = failureKey(ip)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if len(a.failures) >= maxAuthFailures {
		for address, failure := range a.failures {
			if !now.Before(failure.until) {
				delete(a.failures, address)
			}
		}
	}
	entry, tracked := a.failures[ip]
	if !tracked && len(a.failures) >= maxAuthFailures {
		// The table is full: still admit valid credentials, but do not
		// record the failure, so a flood cannot lock out real users.
		return match
	}
	if !now.Before(entry.until) {
		entry = authFailures{until: now.Add(time.Minute)}
	}
	if entry.count >= 5 {
		return false
	}
	if match {
		delete(a.failures, ip)
		return true
	}
	entry.count++
	a.failures[ip] = entry
	return false
}

func readSized(r io.Reader) ([]byte, error) {
	var size [1]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	data := make([]byte, size[0])
	_, err := io.ReadFull(r, data)
	return data, err
}

func negotiateSOCKS(conn *net.TCPConn, auth *socksAuth) bool {
	var version [1]byte
	if _, err := io.ReadFull(conn, version[:]); err != nil || version[0] != socksVersion {
		return false
	}
	methods, err := readSized(conn)
	if err != nil {
		return false
	}
	method := byte(0)
	if auth != nil {
		method = 2
	}
	if !bytes.Contains(methods, []byte{method}) {
		conn.Write([]byte{socksVersion, 255})
		return false
	}
	if _, err := conn.Write([]byte{socksVersion, method}); err != nil {
		return false
	}
	if auth == nil {
		return true
	}
	if _, err := io.ReadFull(conn, version[:]); err != nil || version[0] != 1 {
		return false
	}
	user, err := readSized(conn)
	if err != nil {
		return false
	}
	password, err := readSized(conn)
	if err != nil {
		return false
	}
	if !auth.check(conn.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap(), user, password) {
		conn.Write([]byte{1, 1})
		return false
	}
	_, err = conn.Write([]byte{1, 0})
	return err == nil
}

func socksAddress(r io.Reader) (string, uint16, error) {
	var kind [1]byte
	if _, err := io.ReadFull(r, kind[:]); err != nil {
		return "", 0, err
	}
	var host string
	switch kind[0] {
	case 1, 4:
		ip := make(net.IP, 4)
		if kind[0] == 4 {
			ip = make(net.IP, 16)
		}
		if _, err := io.ReadFull(r, ip); err != nil {
			return "", 0, err
		}
		host = ip.String()
	case 3:
		domain, err := readSized(r)
		if err != nil {
			return "", 0, err
		}
		host = string(domain)
	default:
		return "", 0, errors.New("invalid SOCKS address type")
	}
	var port [2]byte
	_, err := io.ReadFull(r, port[:])
	return host, binary.BigEndian.Uint16(port[:]), err
}

func appendSOCKSAddress(b []byte, addr netip.AddrPort) []byte {
	ip := addr.Addr().Unmap()
	if !ip.IsValid() {
		ip = netip.IPv4Unspecified()
	}
	if ip.Is4() {
		b = append(b, 1)
	} else {
		b = append(b, 4)
	}
	return binary.BigEndian.AppendUint16(append(b, ip.AsSlice()...), addr.Port())
}

func socksReply(w io.Writer, code byte, address netip.AddrPort) error {
	_, err := w.Write(appendSOCKSAddress([]byte{socksVersion, code, 0}, address))
	return err
}

func (n *Node) serveSOCKS(ctx context.Context, conn *net.TCPConn, config Listener, f *frontend) {
	policy := config.Policy
	remote := config.Type == "socks5-remote"
	conn.SetDeadline(time.Now().Add(frontendHandshake))
	if !negotiateSOCKS(conn, f.auth) {
		return
	}
	var cmd [3]byte
	if _, err := io.ReadFull(conn, cmd[:]); err != nil || cmd[0] != socksVersion || cmd[2] != 0 {
		return
	}
	host, port, err := socksAddress(conn)
	if err != nil {
		socksReply(conn, 8, netip.AddrPort{})
		return
	}
	if cmd[1] == socksAssociate && !remote {
		n.associateUDP(ctx, conn, f, policy, host, port)
		return
	}
	if cmd[1] != socksConnect {
		socksReply(conn, 7, netip.AddrPort{})
		return
	}
	// socks5 reaches mesh nodes; socks5-remote hands any host to the
	// target's exit service, which resolves and dials it (like socks5h).
	alias, req := config.Target.Peer, request{Service: config.Target.Service, Host: host, Port: port}
	if !remote {
		var ok bool
		alias, ok = n.registry.Snapshot().Resolve(host)
		req = request{Port: port}
		if !ok {
			port = 0
		}
	}
	if port == 0 || host == "" {
		socksReply(conn, 2, netip.AddrPort{})
		return
	}
	conn.SetDeadline(time.Now().Add(setupTimeout + time.Second))
	release, ok := f.acquire()
	if !ok {
		socksReply(conn, 1, netip.AddrPort{})
		return
	}
	defer release()
	stream, done, err := n.openSession(ctx, alias, req, policy.AllowFwd, f.local)
	if err != nil {
		code := byte(4)
		var status sessionError
		if errors.As(err, &status) {
			switch status {
			case deniedCode, noServiceCode:
				code = 2
			case refusedCode:
				code = 5
			}
		}
		socksReply(conn, code, netip.AddrPort{})
		return
	}
	defer done()
	defer stream.Close()
	if socksReply(conn, 0, netip.AddrPort{}) != nil {
		stream.Reset()
		return
	}
	conn.SetDeadline(time.Time{})
	f.pipe(ctx, conn, stream)
}

type udpPath struct {
	sessionStream
	done chan struct{}
}

func (n *Node) associateUDP(parent context.Context, control *net.TCPConn, f *frontend, policy ListenerPolicy, host string, port uint16) {
	remoteIP := control.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
	requested, err := netip.ParseAddr(host)
	if err != nil || (!requested.IsUnspecified() && requested.Unmap() != remoteIP) {
		socksReply(control, 2, netip.AddrPort{})
		return
	}
	select {
	case f.assoc <- struct{}{}:
	default:
		socksReply(control, 1, netip.AddrPort{})
		return
	}
	defer func() { <-f.assoc }()
	bindIP := control.LocalAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
	udp, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(bindIP, 0)))
	if err != nil {
		socksReply(control, 1, netip.AddrPort{})
		return
	}
	defer udp.Close()
	if socksReply(control, 0, udp.LocalAddr().(*net.UDPAddr).AddrPort()) != nil {
		return
	}
	control.SetDeadline(time.Time{})
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(ctx, func() { udp.Close(); control.Close() })
	defer func() { cancel(); stop() }()
	// Datagrams in either direction keep the association alive.
	touch := watchIdle(ctx, udpIdle, cancel)
	go func() {
		_, _ = io.Copy(io.Discard, control)
		cancel()
	}()
	paths := make(map[peer.ID]*udpPath)
	defer func() {
		for _, path := range paths {
			path.Reset()
		}
	}()
	var sender netip.AddrPort
	buf := make([]byte, maxDatagram)
	for {
		count, from, err := udp.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
		if from.Addr() != remoteIP || (port != 0 && port != from.Port()) || (sender.IsValid() && sender != from) {
			continue
		}
		if count < 4 || !bytes.Equal(buf[:3], []byte{0, 0, 0}) {
			continue
		}
		reader := bytes.NewReader(buf[3:count])
		address, destPort, err := socksAddress(reader)
		if err != nil || destPort == 0 {
			continue
		}
		snapshot := n.registry.Snapshot()
		alias, ok := snapshot.Resolve(address)
		if !ok {
			continue
		}
		node, _ := snapshot.Node(alias)
		id := udpPeerKey(snapshot, alias)
		sender = from
		touch()
		for key, path := range paths {
			select {
			case <-path.done:
				delete(paths, key)
			default:
			}
		}
		path := paths[id]
		if path == nil {
			if len(paths) >= 32 {
				continue
			}
			release, ok := f.acquire()
			if !ok {
				continue
			}
			stream, done, err := n.openSession(ctx, alias, request{UDP: true}, policy.AllowFwd, f.local)
			if err != nil {
				release()
				continue
			}
			path = &udpPath{sessionStream: stream, done: make(chan struct{})}
			paths[id] = path
			client := sender
			go func() {
				defer close(path.done)
				defer release()
				defer done()
				defer stream.Close()
				for {
					srcPort, data, err := readDatagram(stream)
					if err != nil {
						return
					}
					if paceDatagram(ctx, f.limit[1], len(data)) != nil {
						return
					}
					packet := appendSOCKSAddress([]byte{0, 0, 0}, netip.AddrPortFrom(node.IPv6, srcPort))
					if len(packet)+len(data) <= maxDatagram {
						if _, err := udp.WriteToUDPAddrPort(append(packet, data...), client); err == nil {
							touch()
						}
					}
				}
			}()
		}
		data := buf[count-reader.Len() : count]
		if paceDatagram(ctx, f.limit[0], len(data)) != nil {
			return
		}
		if path.SetWriteDeadline(time.Now().Add(setupTimeout)) != nil || writeDatagram(path, destPort, data) != nil {
			path.Reset()
		} else {
			path.SetWriteDeadline(time.Time{})
		}
	}
}
