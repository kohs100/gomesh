package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"
)

// Backend servers that run on target hosts, bound to loopback only.

func helper(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: gmtest helper tcp-echo|udp-echo|udp-push <addr>")
	}
	kind, addr := args[0], args[1]
	switch kind {
	case "tcp-echo":
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		log.Printf("listening %s %s", kind, l.Addr())
		for {
			conn, err := l.Accept()
			if err != nil {
				return err
			}
			go func() {
				defer conn.Close()
				io.Copy(conn, conn)
				conn.(*net.TCPConn).CloseWrite()
			}()
		}
	case "udp-echo":
		conn, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		log.Printf("listening %s %s", kind, conn.LocalAddr())
		buf := make([]byte, 65536)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return err
			}
			conn.WriteTo(buf[:n], from)
		}
	case "udp-push":
		// After any datagram, send one datagram per second to its sender for
		// pushDuration, without expecting anything further from the client.
		conn, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		log.Printf("listening %s %s", kind, conn.LocalAddr())
		var mu sync.Mutex
		active := make(map[string]bool)
		buf := make([]byte, 65536)
		for {
			_, from, err := conn.ReadFrom(buf)
			if err != nil {
				return err
			}
			mu.Lock()
			if active[from.String()] {
				mu.Unlock()
				continue
			}
			active[from.String()] = true
			mu.Unlock()
			go func() {
				start := time.Now()
				for seq := 0; time.Since(start) < pushDuration; seq++ {
					conn.WriteTo(fmt.Appendf(nil, "push %d %.0f", seq, time.Since(start).Seconds()), from)
					time.Sleep(time.Second)
				}
				mu.Lock()
				delete(active, from.String())
				mu.Unlock()
			}()
		}
	}
	return fmt.Errorf("unknown helper %q", kind)
}

const pushDuration = 160 * time.Second
