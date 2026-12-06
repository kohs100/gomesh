package mesh

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func (n *Node) dnsResponse(query []byte) []byte {
	var request dnsmessage.Message
	if request.Unpack(query) != nil || request.Header.Response {
		return nil
	}
	answer := dnsmessage.Message{Header: dnsmessage.Header{
		ID: request.ID, Response: true, Authoritative: true, RecursionDesired: request.RecursionDesired,
	}, Questions: request.Questions}
	r := n.registry.Snapshot()
	switch {
	case len(request.Questions) != 1:
		answer.Header.RCode = dnsmessage.RCodeFormatError
	case request.OpCode != 0:
		answer.Header.RCode = dnsmessage.RCodeNotImplemented
	default:
		q := request.Questions[0]
		name := strings.ToLower(q.Name.String())
		suffix := "." + r.Domain() + "."
		switch {
		case !strings.HasSuffix(name, suffix) && name != r.Domain()+".":
			answer.Header.Authoritative = false
			answer.Header.RCode = dnsmessage.RCodeRefused
		case name == r.Domain()+".":
			// The zone apex exists and has no application records.
		default:
			alias, found := r.Resolve(name)
			if !found {
				answer.Header.RCode = dnsmessage.RCodeNameError
			} else if q.Type == dnsmessage.TypeAAAA && q.Class == dnsmessage.ClassINET {
				node, _ := r.Node(alias)
				answer.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 15},
					Body:   &dnsmessage.AAAAResource{AAAA: node.IPv6.As16()},
				}}
			}
		}
	}
	wire, _ := answer.Pack()
	return wire
}

func (n *Node) serveDNS(ctx context.Context, address string) error {
	tcp, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp", tcp.Addr().String())
	if err != nil {
		return err
	}
	defer udp.Close()
	stop := context.AfterFunc(ctx, func() { tcp.Close(); udp.Close() })
	defer stop()
	tcpDone := make(chan struct{})
	go func() {
		defer close(tcpDone)
		buf := make([]byte, 4096)
		for {
			count, peer, err := udp.ReadFrom(buf)
			if err != nil {
				if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
				continue
			}
			if result := n.dnsResponse(buf[:count]); result != nil {
				udp.WriteTo(result, peer)
			}
		}
	}()
	defer func() { udp.Close(); <-tcpDone }()
	var delay time.Duration
	for {
		conn, err := tcp.Accept()
		if err != nil {
			if retryAccept(ctx, "dns "+address, err, &delay) {
				continue
			}
			return err
		}
		delay = 0
		go func() {
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			for {
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				var size [2]byte
				if _, err := io.ReadFull(conn, size[:]); err != nil {
					return
				}
				count := binary.BigEndian.Uint16(size[:])
				if count > 4096 {
					return
				}
				query := make([]byte, count)
				if _, err := io.ReadFull(conn, query); err != nil {
					return
				}
				response := n.dnsResponse(query)
				if response == nil {
					return
				}
				if _, err := conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(response))), response...)); err != nil {
					return
				}
			}
		}()
	}
}
