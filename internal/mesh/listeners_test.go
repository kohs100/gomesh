package mesh

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func loopbackAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func dialFrontend(t *testing.T, ctx context.Context, address string) *net.TCPConn {
	t.Helper()
	for {
		conn, err := net.DialTimeout("tcp4", address, 200*time.Millisecond)
		if err == nil {
			tcp := conn.(*net.TCPConn)
			tcp.SetDeadline(time.Now().Add(3 * time.Second))
			return tcp
		}
		select {
		case <-ctx.Done():
			t.Fatal(err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func socksRequest(t *testing.T, conn net.Conn, cmd byte, address []byte) netip.AddrPort {
	t.Helper()
	check := func(data, want []byte) {
		t.Helper()
		if _, err := conn.Write(data); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, len(want))
		if _, err := io.ReadFull(conn, reply); err != nil || !bytes.Equal(reply, want) {
			t.Fatalf("SOCKS negotiation: %v, %v", reply, err)
		}
	}
	check([]byte{5, 1, 2}, []byte{5, 2})
	check([]byte("\x01\x04user\x06secret"), []byte{1, 0})
	check(append([]byte{5, cmd, 0}, address...), []byte{5, 0, 0})
	host, port, err := socksAddress(conn)
	if err != nil {
		t.Fatal(err)
	}
	return netip.AddrPortFrom(netip.MustParseAddr(host), port)
}

func testTCPFrontend(t *testing.T, ctx context.Context, address, domain string, port uint16, payload []byte) {
	t.Helper()
	conn := dialFrontend(t, ctx, address)
	defer conn.Close()
	if domain != "" {
		dest := append([]byte{3, byte(len(domain))}, []byte(domain)...)
		socksRequest(t, conn, socksConnect, binary.BigEndian.AppendUint16(dest, port))
	}
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	conn.CloseWrite()
	reply, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(reply, payload) {
		t.Fatalf("frontend echo: %q %v", reply, err)
	}
}

func testUDPFrontend(t *testing.T, ctx context.Context, address string, port uint16, payload []byte) {
	t.Helper()
	control := dialFrontend(t, ctx, address)
	defer control.Close()
	relay := socksRequest(t, control, socksAssociate, []byte{1, 0, 0, 0, 0, 0, 0})
	conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(relay))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	overlay := netip.MustParseAddr("fd00::2")
	header := appendSOCKSAddress([]byte{0, 0, 0}, netip.AddrPortFrom(overlay, port))
	packet := append(header, payload...)
	if _, err := conn.Write(packet); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 4096)
	count, err := conn.Read(reply)
	if err != nil || !bytes.Equal(reply[:count], packet) {
		t.Fatalf("UDP echo: %x, %v", reply[:count], err)
	}
	blocked, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer blocked.Close()
	blockedPort := uint16(blocked.LocalAddr().(*net.UDPAddr).Port)
	badPort := append(appendSOCKSAddress([]byte{0, 0, 0}, netip.AddrPortFrom(overlay, blockedPort)), payload...)
	if _, err := conn.Write(badPort); err != nil {
		t.Fatal(err)
	}
	blocked.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, err := blocked.Read(reply); err == nil {
		t.Fatal("UDP reached a listener outside the inbound ACL")
	} else if timeout, ok := err.(net.Error); !ok || !timeout.Timeout() {
		t.Fatal(err)
	}
	packet[2] = 1
	conn.SetDeadline(time.Now().Add(150 * time.Millisecond))
	if _, err := conn.Write(packet); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(reply); err == nil {
		t.Fatal("SOCKS forwarded a fragmented datagram")
	} else if timeout, ok := err.(net.Error); !ok || !timeout.Timeout() {
		t.Fatal(err)
	}
}

func testDNSFrontend(t *testing.T, address string) {
	t.Helper()
	conn, err := net.DialTimeout("udp4", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	for _, tc := range []struct {
		name    string
		kind    dnsmessage.Type
		rcode   dnsmessage.RCode
		answers int
	}{
		{"b.mesh.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, 1},
		{"b.mesh.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, 0},
		{"missing.mesh.", dnsmessage.TypeAAAA, dnsmessage.RCodeNameError, 0},
		{"example.org.", dnsmessage.TypeAAAA, dnsmessage.RCodeRefused, 0},
	} {
		q := dnsmessage.Message{Header: dnsmessage.Header{ID: 11}, Questions: []dnsmessage.Question{
			{Name: dnsmessage.MustNewName(tc.name), Type: tc.kind, Class: dnsmessage.ClassINET},
		}}
		query, err := q.Pack()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(query); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 512)
		count, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		var response dnsmessage.Message
		if err := response.Unpack(buf[:count]); err != nil {
			t.Fatal(err)
		}
		if response.ID != 11 || response.RCode != tc.rcode || len(response.Answers) != tc.answers {
			t.Fatalf("DNS %s %s: %+v", tc.name, tc.kind, response)
		}
	}
}
