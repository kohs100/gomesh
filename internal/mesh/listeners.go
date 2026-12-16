package mesh

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

type Listener struct {
	Name, Type, Listen string
	Device             string // type tun: a TUN device provisioned for this user
	Policy             ListenerPolicy
	Target             struct {
		Peer    string
		Port    uint16
		Service string // type socks5-remote: the target's exit service
	}
	Auth struct {
		Type            string
		CredentialsFile string `yaml:"credentials_file"`
	}
}

type ListenerPolicy struct {
	AllowFwd    string `yaml:"allow_fwd"`
	Bandwidth   string
	MaxSessions int `yaml:"max_sessions"`
}

func validateListeners(config []Listener) error {
	names := make(map[string]bool)
	tuns := 0
	for _, l := range config {
		if l.Name == "" || names[l.Name] || l.Policy.MaxSessions < 0 {
			return fmt.Errorf("invalid listener %q", l.Name)
		}
		names[l.Name] = true
		if _, err := bandwidth(l.Policy.Bandwidth); err != nil {
			return err
		}
		if l.Type == "tun" {
			tuns++
			if l.Device == "" || len(l.Device) >= 16 || l.Listen != "" || tuns > 1 {
				return fmt.Errorf("listener %q: a node has at most one tun listener, with a device name (under 16 bytes) and no listen address", l.Name)
			}
			continue
		}
		if l.Device != "" {
			return fmt.Errorf("listener %q: device is only for type tun", l.Name)
		}
		if _, _, err := net.SplitHostPort(l.Listen); err != nil {
			return fmt.Errorf("listener %q: %w", l.Name, err)
		}
		switch l.Type {
		case "tcp":
			if l.Target.Peer == "" || l.Target.Port == 0 || l.Target.Service != "" {
				return fmt.Errorf("listener %q requires a target peer and port", l.Name)
			}
		case "dns":
		case "socks5", "socks5-remote":
			if (l.Type == "socks5-remote") != (l.Target.Peer != "" && l.Target.Service != "") || l.Target.Port != 0 {
				return fmt.Errorf("listener %q: target.peer and target.service are for type socks5-remote, which requires both", l.Name)
			}
			if l.Auth.Type == "" && !loopbackListen(l.Listen) {
				return fmt.Errorf("non-loopback SOCKS listener %q requires authentication", l.Name)
			}
			if l.Auth.Type != "" && (l.Auth.Type != "userpass" || l.Auth.CredentialsFile == "") {
				return fmt.Errorf("invalid SOCKS authentication for %q", l.Name)
			}
		default:
			return fmt.Errorf("unknown listener type %q", l.Type)
		}
	}
	return nil
}

// loopbackListen reports whether a listen address only takes clients on
// this host.
func loopbackListen(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	ip, _ := netip.ParseAddr(host)
	return ip.IsLoopback() || host == "localhost"
}

type frontend struct {
	limit [2]*rate.Limiter
	slots chan struct{}
	assoc chan struct{}
	auth  *socksAuth
	// local: every client of this frontend is on this host, so a session
	// to this node itself may reach its ports without an inbound rule
	// (they are reachable over localhost anyway). True for loopback SOCKS,
	// TUN (which drops forwarded traffic) and tcp listeners, whose target
	// is fixed by the node's own config.
	local bool
}

func (f *frontend) acquire() (func(), bool) {
	if f.slots == nil {
		return func() {}, true
	}
	select {
	case f.slots <- struct{}{}:
		return func() { <-f.slots }, true
	default:
		return nil, false
	}
}

func (n *Node) ServeListeners(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errorsOut := make(chan error, len(n.config.Listeners))
	var servers sync.WaitGroup
	defer func() { cancel(); servers.Wait() }()
	for _, config := range n.config.Listeners {
		servers.Go(func() {
			if err := n.serveListener(ctx, config); err != nil && ctx.Err() == nil {
				errorsOut <- fmt.Errorf("listener %s: %w", config.Name, err)
			}
		})
	}
	select {
	case err := <-errorsOut:
		return err
	case <-ctx.Done():
		return nil
	}
}

// retryAccept decides what to do after Accept fails. Errors on a listener that
// is still open (such as EMFILE or ECONNABORTED) are temporary: it logs them,
// waits with exponential backoff and reports true. It reports false once the
// listener is closed or ctx is done. Reset *delay to 0 after a successful Accept.
func retryAccept(ctx context.Context, name string, err error, delay *time.Duration) bool {
	if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
		return false
	}
	*delay = min(max(*delay*2, 5*time.Millisecond), time.Second)
	log.Printf("%s: accept: %v; retrying in %v", name, err, *delay)
	select {
	case <-ctx.Done():
		return false
	case <-time.After(*delay):
		return true
	}
}

func (n *Node) serveListener(ctx context.Context, config Listener) error {
	if config.Type == "dns" {
		return n.serveDNS(ctx, config.Listen)
	}
	bps, _ := bandwidth(config.Policy.Bandwidth)
	f := frontend{limit: [2]*rate.Limiter{newLimiter(bps), newLimiter(bps)}, assoc: make(chan struct{}, 64)}
	if config.Policy.MaxSessions > 0 {
		f.slots = make(chan struct{}, config.Policy.MaxSessions)
	}
	switch config.Type {
	case "tun", "tcp":
		f.local = true
	case "socks5", "socks5-remote":
		f.local = loopbackListen(config.Listen)
	}
	if config.Type == "tun" {
		return n.serveTUN(ctx, config, &f)
	}
	if config.Auth.Type != "" {
		auth, err := loadSocksAuth(config.Auth.CredentialsFile)
		if err != nil {
			return err
		}
		f.auth = auth
	}
	listener, err := net.Listen("tcp", config.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	var delay time.Duration
	for {
		conn, err := listener.(*net.TCPListener).AcceptTCP()
		if err != nil {
			if retryAccept(ctx, "listener "+config.Name, err, &delay) {
				continue
			}
			return err
		}
		delay = 0
		go func() {
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			if config.Type == "socks5" || config.Type == "socks5-remote" {
				n.serveSOCKS(ctx, conn, config, &f)
				return
			}
			release, ok := f.acquire()
			if !ok {
				return
			}
			defer release()
			if stream, done, err := n.openSession(ctx, config.Target.Peer, request{Port: config.Target.Port}, config.Policy.AllowFwd, f.local); err == nil {
				defer done()
				f.pipe(ctx, conn, stream)
			}
		}()
	}
}

type paced struct {
	duplex
	ctx  context.Context
	rate *rate.Limiter
}

func (p paced) Write(b []byte) (int, error) {
	if p.rate == nil {
		return p.duplex.Write(b)
	}
	var sent int
	for len(b) > 0 {
		n := min(len(b), p.rate.Burst())
		if err := p.rate.WaitN(p.ctx, n); err != nil {
			return sent, err
		}
		count, err := p.duplex.Write(b[:n])
		sent += count
		if err != nil {
			return sent, err
		}
		if count != n {
			return sent, errors.New("short paced write")
		}
		b = b[n:]
	}
	return sent, nil
}

func (f *frontend) pipe(ctx context.Context, conn duplex, stream sessionStream) {
	defer stream.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	abort := func() { cancel(); stream.Reset(); conn.Close() }
	stop := context.AfterFunc(ctx, func() { stream.Reset(); conn.Close() })
	defer stop()
	bridge(paced{conn, ctx, f.limit[1]}, paced{stream, ctx, f.limit[0]}, abort)
}

func paceDatagram(ctx context.Context, limiter *rate.Limiter, count int) error {
	if limiter == nil {
		return nil
	}
	for count > 0 {
		n := min(count, limiter.Burst())
		if err := limiter.WaitN(ctx, n); err != nil {
			return err
		}
		count -= n
	}
	return nil
}

const frontendHandshake = 10 * time.Second
