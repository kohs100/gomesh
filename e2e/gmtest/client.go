package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// socksError carries a SOCKS5 reply code other than success.
type socksError byte

func (e socksError) Error() string { return fmt.Sprintf("SOCKS reply %d", byte(e)) }

type socksAuthError struct{}

func (socksAuthError) Error() string { return "SOCKS authentication rejected" }

type socksOptions struct {
	user, pass string
	source     net.IP // local address to dial from, if set
	timeout    time.Duration
}

func socksHandshake(proxy string, o socksOptions) (*net.TCPConn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	if o.source != nil {
		d.LocalAddr = &net.TCPAddr{IP: o.source}
	}
	raw, err := d.Dial("tcp", proxy)
	if err != nil {
		return nil, err
	}
	conn := raw.(*net.TCPConn)
	conn.SetDeadline(time.Now().Add(cmpDuration(o.timeout, 20*time.Second)))
	method := byte(0)
	if o.user != "" {
		method = 2
	}
	if _, err := conn.Write([]byte{5, 1, method}); err != nil {
		conn.Close()
		return nil, err
	}
	var reply [2]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil || reply != [2]byte{5, method} {
		conn.Close()
		return nil, fmt.Errorf("SOCKS method negotiation: %v %v", reply, err)
	}
	if method == 2 {
		msg := append([]byte{1, byte(len(o.user))}, o.user...)
		msg = append(append(msg, byte(len(o.pass))), o.pass...)
		if _, err := conn.Write(msg); err != nil {
			conn.Close()
			return nil, err
		}
		if _, err := io.ReadFull(conn, reply[:]); err != nil {
			conn.Close()
			return nil, err
		}
		if reply[1] != 0 {
			conn.Close()
			return nil, socksAuthError{}
		}
	}
	return conn, nil
}

func cmpDuration(a, b time.Duration) time.Duration {
	if a != 0 {
		return a
	}
	return b
}

func socksAddr(host string, port uint16) []byte {
	var b []byte
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4() {
			b = append([]byte{1}, ip.AsSlice()...)
		} else {
			b = append([]byte{4}, ip.AsSlice()...)
		}
	} else {
		b = append([]byte{3, byte(len(host))}, host...)
	}
	return binary.BigEndian.AppendUint16(b, port)
}

func readSocksReply(conn net.Conn) (netip.AddrPort, error) {
	var head [4]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return netip.AddrPort{}, err
	}
	if head[1] != 0 {
		return netip.AddrPort{}, socksError(head[1])
	}
	size := 4
	if head[3] == 4 {
		size = 16
	}
	rest := make([]byte, size+2)
	if _, err := io.ReadFull(conn, rest); err != nil {
		return netip.AddrPort{}, err
	}
	ip, _ := netip.AddrFromSlice(rest[:size])
	return netip.AddrPortFrom(ip, binary.BigEndian.Uint16(rest[size:])), nil
}

func socksConnect(proxy, host string, port uint16, o socksOptions) (*net.TCPConn, error) {
	conn, err := socksHandshake(proxy, o)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append([]byte{5, 1, 0}, socksAddr(host, port)...)); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := readSocksReply(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// echoCheck sends size random bytes through conn and checks the echo.
func echoCheck(conn *net.TCPConn, size int) (time.Duration, error) {
	payload := make([]byte, size)
	rand.Read(payload)
	start := time.Now()
	conn.SetDeadline(time.Now().Add(120 * time.Second))
	errc := make(chan error, 1)
	go func() {
		_, err := conn.Write(payload)
		if err == nil {
			err = conn.CloseWrite()
		}
		errc <- err
	}()
	got, err := io.ReadAll(conn)
	if werr := <-errc; werr != nil && err == nil {
		err = werr
	}
	if err != nil {
		return 0, err
	}
	if sha256.Sum256(got) != sha256.Sum256(payload) {
		return 0, fmt.Errorf("echo mismatch: sent %d bytes, got %d", len(payload), len(got))
	}
	return time.Since(start), nil
}

// udpAssociation is a SOCKS5 UDP ASSOCIATE session.
type udpAssociation struct {
	control *net.TCPConn
	udp     *net.UDPConn
}

func socksAssociate(proxy string, o socksOptions) (*udpAssociation, error) {
	conn, err := socksHandshake(proxy, o)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append([]byte{5, 3, 0}, socksAddr("0.0.0.0", 0)...)); err != nil {
		conn.Close()
		return nil, err
	}
	relay, err := readSocksReply(conn)
	if err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	udp, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(relay))
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &udpAssociation{control: conn, udp: udp}, nil
}

func (a *udpAssociation) Close() { a.udp.Close(); a.control.Close() }

func (a *udpAssociation) send(host string, port uint16, data []byte) error {
	_, err := a.udp.Write(append(append([]byte{0, 0, 0}, socksAddr(host, port)...), data...))
	return err
}

// recv returns the next datagram's source and payload.
func (a *udpAssociation) recv(timeout time.Duration) (netip.AddrPort, []byte, error) {
	buf := make([]byte, 65536)
	a.udp.SetReadDeadline(time.Now().Add(timeout))
	n, err := a.udp.Read(buf)
	if err != nil {
		return netip.AddrPort{}, nil, err
	}
	if n < 10 || buf[3] != 4 && buf[3] != 1 {
		return netip.AddrPort{}, nil, errors.New("malformed SOCKS UDP reply")
	}
	size := 4
	if buf[3] == 4 {
		size = 16
	}
	ip, _ := netip.AddrFromSlice(buf[4 : 4+size])
	port := binary.BigEndian.Uint16(buf[4+size:])
	return netip.AddrPortFrom(ip, port), bytes.Clone(buf[6+size : n]), nil
}

// udpEcho sends a datagram to host:port until the same payload comes back.
func (a *udpAssociation) udpEcho(host string, port uint16, total time.Duration) (netip.AddrPort, error) {
	payload := make([]byte, 512)
	rand.Read(payload)
	deadline := time.Now().Add(total)
	for time.Now().Before(deadline) {
		if err := a.send(host, port, payload); err != nil {
			return netip.AddrPort{}, err
		}
		for {
			from, data, err := a.recv(time.Second)
			if err != nil {
				break
			}
			if bytes.Equal(data, payload) {
				return from, nil
			}
		}
	}
	return netip.AddrPort{}, fmt.Errorf("no UDP echo from %s:%d within %v", host, port, total)
}

func dnsQuery(server, name string, kind dnsmessage.Type) (dnsmessage.Message, error) {
	q := dnsmessage.Message{Header: dnsmessage.Header{ID: 7, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: kind, Class: dnsmessage.ClassINET}}}
	packet, err := q.Pack()
	if err != nil {
		return dnsmessage.Message{}, err
	}
	conn, err := net.Dial("udp", server)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(packet); err != nil {
		return dnsmessage.Message{}, err
	}
	buf := make([]byte, 1500)
	n, err := conn.Read(buf)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	var m dnsmessage.Message
	return m, m.Unpack(buf[:n])
}
