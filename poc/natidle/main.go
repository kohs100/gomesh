// natidle: measure how long idle TCP/UDP NAT/firewall state survives.
//
//	natidle server <port>                       # public host
//	natidle client <host:port> <delays,...>     # behind NAT / firewall
//
// For each delay d the client opens one TCP conn and one UDP socket, sends d,
// then stays completely idle. The server waits d seconds and sends a probe back.
// If the probe arrives, the state survived d seconds of idleness.
// TCP keepalive is disabled on both ends so it cannot refresh the state.
package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func ts() string { return time.Now().Format("15:04:05") }

func main() {
	switch os.Args[1] {
	case "server":
		server(os.Args[2])
	case "client":
		client(os.Args[2], os.Args[3])
	}
}

func server(port string) {
	lc := net.ListenConfig{KeepAlive: -1}
	ln, err := lc.Listen(context.Background(), "tcp", ":"+port)
	must(err)
	pc, err := net.ListenPacket("udp", ":"+port)
	must(err)
	fmt.Println(ts(), "listening tcp/udp", port)
	go func() {
		for {
			c, err := ln.Accept()
			must(err)
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				d, _ := strconv.Atoi(strings.TrimSpace(line))
				time.Sleep(time.Duration(d) * time.Second)
				_, err = c.Write([]byte("probe\n"))
				fmt.Println(ts(), "tcp probe", c.RemoteAddr(), "after", d, "s write err:", err)
				time.Sleep(60 * time.Second) // keep open so retransmits can still land
			}(c)
		}
	}()
	buf := make([]byte, 64)
	for {
		n, addr, err := pc.ReadFrom(buf)
		must(err)
		msg := strings.TrimSpace(string(buf[:n]))
		if strings.HasPrefix(msg, "a") {
			msg = msg[1:]
			pc.WriteTo([]byte("ack"), addr)
		}
		d, _ := strconv.Atoi(msg)
		go func(addr net.Addr, d int) {
			time.Sleep(time.Duration(d) * time.Second)
			// send 3 probes, 1s apart, in case of loss
			for i := 0; i < 3; i++ {
				pc.WriteTo([]byte("probe"), addr)
				time.Sleep(time.Second)
			}
			fmt.Println(ts(), "udp probe", addr, "after", d, "s")
		}(addr, d)
	}
}

type result struct {
	proto string
	delay int
	ok    bool
}

func client(server, delaysCSV string) {
	var delays []int
	for _, f := range strings.Split(delaysCSV, ",") {
		d, err := strconv.Atoi(f)
		must(err)
		delays = append(delays, d)
	}
	var mu sync.Mutex
	var results []result
	var wg sync.WaitGroup
	record := func(r result) {
		mu.Lock()
		results = append(results, r)
		mu.Unlock()
		fmt.Printf("%s %s idle %4ds -> %s\n", ts(), r.proto, r.delay, map[bool]string{true: "ALIVE", false: "EXPIRED"}[r.ok])
	}
	dialer := net.Dialer{KeepAlive: -1, Timeout: 10 * time.Second}
	for _, d := range delays {
		wg.Add(2)
		go func(d int) { // TCP
			defer wg.Done()
			c, err := dialer.Dial("tcp", server)
			must(err)
			defer c.Close()
			fmt.Fprintf(c, "%d\n", d)
			c.SetReadDeadline(time.Now().Add(time.Duration(d)*time.Second + 45*time.Second))
			line, err := bufio.NewReader(c).ReadString('\n')
			record(result{"tcp", d, err == nil && strings.HasPrefix(line, "probe")})
		}(d)
		go func(d int) { // UDP
			defer wg.Done()
			c, err := net.Dial("udp", server)
			must(err)
			defer c.Close()
			buf := make([]byte, 16)
			if os.Getenv("UDP_ASSURED") == "1" {
				fmt.Fprintf(c, "a%d", d)
				c.SetReadDeadline(time.Now().Add(5 * time.Second))
				if n, err := c.Read(buf); err != nil || string(buf[:n]) != "ack" {
					fmt.Println("no ack:", err)
				}
			} else {
				fmt.Fprintf(c, "%d", d)
			}
			c.SetReadDeadline(time.Now().Add(time.Duration(d)*time.Second + 20*time.Second))
			n, err := c.Read(buf)
			record(result{"udp", d, err == nil && string(buf[:n]) == "probe"})
		}(d)
	}
	wg.Wait()
	sort.Slice(results, func(i, j int) bool {
		if results[i].proto != results[j].proto {
			return results[i].proto < results[j].proto
		}
		return results[i].delay < results[j].delay
	})
	fmt.Println("\nSUMMARY")
	for _, r := range results {
		fmt.Printf("  %s %5ds %v\n", r.proto, r.delay, r.ok)
	}
}
