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
	Policy             ListenerPolicy
	Target             struct {
		Peer string
		Port uint16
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
	for _, l := range config {
		if l.Name == "" || names[l.Name] || l.Policy.MaxSessions < 0 {
			return fmt.Errorf("invalid listener %q", l.Name)
		}
		names[l.Name] = true
		host, _, err := net.SplitHostPort(l.Listen)
		if err != nil {
			return fmt.Errorf("listener %q: %w", l.Name, err)
		}
		if _, err := bandwidth(l.Policy.Bandwidth); err != nil {
			return err
		}
		switch l.Type {
		case "tcp":
			if l.Target.Peer == "" || l.Target.Port == 0 {
				return fmt.Errorf("listener %q requires a target", l.Name)
			}
		case "dns":
		case "socks5":
			ip, _ := netip.ParseAddr(host)
			if l.Auth.Type == "" && !ip.IsLoopback() && host != "localhost" {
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

type frontend struct {
	limit [2]*rate.Limiter
	slots chan struct{}
	assoc chan struct{}
	auth  *socksAuth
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
			if config.Type == "socks5" {
				n.serveSOCKS(ctx, conn, config.Policy, &f)
				return
			}
			release, ok := f.acquire()
			if !ok {
				return
			}
			defer release()
			if stream, done, err := n.openSession(ctx, config.Target.Peer, request{Port: config.Target.Port}, config.Policy.AllowFwd); err == nil {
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

func (f *frontend) pipe(ctx context.Context, conn *net.TCPConn, stream sessionStream) {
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
