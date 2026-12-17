// gomesh-dash serves a web dashboard of the mesh. It reads everything from
// the local daemon's control socket (docs/control.md) and needs no identity
// or registry of its own: what it shows is what this node's daemon may see,
// so each node's metrics rule still decides. It listens on localhost by
// default; never put it on the overlay, where it would hand every node's
// metrics to whoever reaches the port.
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"gomesh/internal/mesh"
	"gomesh/internal/registry"
)

//go:embed web
var webFS embed.FS

const historyLength = 240 // samples kept per node (1 hour at the default interval)

func main() {
	defaultSocket := os.Getenv("GOMESH_CONTROL_SOCKET")
	if defaultSocket == "" {
		defaultSocket = "/var/lib/gomesh/control.sock"
	}
	listen := flag.String("listen", "127.0.0.1:8090", "address to serve on: host:port, or unix:/path (made 0660, group of the control socket)")
	socket := flag.String("socket", defaultSocket, "the gomesh daemon's control socket")
	interval := flag.Duration("interval", 15*time.Second, "how often to poll the daemon")
	hosts := flag.String("allow-host", "", "extra comma-separated Host header names to accept besides localhost (DNS rebinding guard)")
	noDaemon := flag.String("expect-down", "", "comma-separated aliases that run without a daemon (--nodaemon hosts): shown, but not alerted on when they do not answer")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *listen, *socket, *interval, *hosts, splitList(*noDaemon)); err != nil {
		log.Fatal(err)
	}
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func run(ctx context.Context, listen, socket string, interval time.Duration, hosts string, noDaemon []string) error {
	d := &dashboard{socket: socket, interval: interval, noDaemon: noDaemon, history: make(map[string]*series), clients: make(map[chan []byte]struct{})}
	listener, err := listenOn(listen, socket)
	if err != nil {
		return err
	}
	allowed := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	for _, h := range splitList(hosts) {
		allowed[h] = true
	}
	web, _ := fs.Sub(webFS, "web")
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(web))
	mux.HandleFunc("GET /api/snapshot", d.serveSnapshot)
	mux.HandleFunc("GET /api/events", d.serveEvents)
	mux.HandleFunc("GET /metrics", d.serveMetrics)
	server := &http.Server{Handler: hostGuard(allowed, mux), ReadHeaderTimeout: 10 * time.Second}
	go d.poll(ctx)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		server.Shutdown(shutdown)
	}()
	log.Printf("serving on %s, polling %s every %s", listen, socket, interval)
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// listenOn opens a TCP address, or with "unix:" a socket file that only the
// control socket's group may use, so the dashboard is no more open than
// the daemon's own control socket.
func listenOn(listen, control string) (net.Listener, error) {
	path, isUnix := strings.CutPrefix(listen, "unix:")
	if !isUnix {
		return net.Listen("tcp", listen)
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		os.Remove(path)
	}
	old := syscall.Umask(0o117)
	listener, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(control); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			os.Chown(path, -1, int(st.Gid))
		}
	}
	return listener, os.Chmod(path, 0o660)
}

// hostGuard refuses requests for other host names, so a web page that
// rebinds its own name to 127.0.0.1 cannot read the dashboard.
func hostGuard(allowed map[string]bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !allowed[strings.Trim(host, "[]")] {
			http.Error(w, "host not allowed (see -allow-host)", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'")
		next.ServeHTTP(w, r)
	})
}

type registryNode struct {
	Alias     string   `json:"alias"`
	PeerID    string   `json:"peer_id"`
	IPv6      string   `json:"ipv6"`
	Tags      []string `json:"tags"`
	Relay     bool     `json:"relay"`
	Endpoints int      `json:"endpoints"`
}

type registryView struct {
	Self        string         `json:"self"`
	Revision    uint64         `json:"revision"`
	Source      string         `json:"source"`
	FromCache   bool           `json:"started_from_cache"`
	LastSuccess time.Time      `json:"last_success"`
	LastAttempt time.Time      `json:"last_attempt"`
	LastError   string         `json:"last_error,omitempty"`
	Domain      string         `json:"domain"`
	Nodes       []registryNode `json:"nodes"`
}

// report is a status or metrics answer for every node; node bodies pass
// through to the page as the daemon sent them.
type report struct {
	Nodes    map[string]json.RawMessage `json:"nodes"`
	Failures map[string]string          `json:"failures,omitempty"`
}

type series struct {
	Time []int64   `json:"t"`
	CPU  []float64 `json:"cpu"`
	Mem  []float64 `json:"mem"`
}

type snapshot struct {
	Polled   time.Time          `json:"polled"`
	Took     float64            `json:"took_seconds"`
	Interval float64            `json:"interval_seconds"`
	NoDaemon []string           `json:"no_daemon,omitempty"`
	Error    string             `json:"error,omitempty"`
	Registry *registryView      `json:"registry,omitempty"`
	Status   *report            `json:"status,omitempty"`
	Metrics  *report            `json:"metrics,omitempty"`
	History  map[string]*series `json:"history"`
}

type dashboard struct {
	socket   string
	interval time.Duration
	noDaemon []string
	mu       sync.Mutex
	latest   []byte
	last     *snapshot // for /metrics
	history  map[string]*series
	clients  map[chan []byte]struct{}
}

func (d *dashboard) poll(ctx context.Context) {
	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()
	for {
		d.publish(d.collect(ctx))
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *dashboard) collect(ctx context.Context) snapshot {
	start := time.Now()
	s := snapshot{Polled: start, Interval: d.interval.Seconds(), NoDaemon: d.noDaemon}
	var errs []string
	if view, err := d.readRegistry(ctx); err != nil {
		errs = append(errs, "registry: "+err.Error())
	} else {
		s.Registry = view
	}
	var wg sync.WaitGroup
	var status, metrics *report
	var statusErr, metricsErr error
	wg.Go(func() { status, statusErr = d.readReport(ctx, false) })
	wg.Go(func() { metrics, metricsErr = d.readReport(ctx, true) })
	wg.Wait()
	if statusErr != nil {
		errs = append(errs, "status: "+statusErr.Error())
	}
	if metricsErr != nil {
		errs = append(errs, "metrics: "+metricsErr.Error())
	}
	s.Status, s.Metrics = status, metrics
	s.Error = strings.Join(errs, "; ")
	s.Took = time.Since(start).Seconds()
	return s
}

func (d *dashboard) readRegistry(ctx context.Context) (*registryView, error) {
	var out bytes.Buffer
	if err := mesh.ReadRegistry(ctx, d.socket, true, &out); err != nil {
		return nil, err
	}
	var raw struct {
		registryView
		Document string `json:"document"`
	}
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		return nil, err
	}
	view := raw.registryView
	r, err := registry.Parse([]byte(raw.Document))
	if err != nil {
		return nil, err
	}
	view.Domain = r.Domain()
	for _, alias := range r.Aliases() {
		node, _ := r.Node(alias)
		view.Nodes = append(view.Nodes, registryNode{
			Alias: alias, PeerID: node.PeerID, IPv6: node.IPv6.String(), Tags: node.Tags,
			Relay: node.Relay.Enabled, Endpoints: len(node.Endpoints),
		})
	}
	return &view, nil
}

func (d *dashboard) readReport(ctx context.Context, metrics bool) (*report, error) {
	var out bytes.Buffer
	if err := mesh.ReadStatus(ctx, d.socket, "--all", true, metrics, &out); err != nil {
		return nil, err
	}
	var r report
	return &r, json.Unmarshal(out.Bytes(), &r)
}

// publish records history from the metrics and sends the snapshot to every
// open event stream.
func (d *dashboard) publish(s snapshot) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.Metrics != nil {
		for alias, body := range s.Metrics.Nodes {
			var m struct {
				Host *struct {
					CPU    struct{ Utilization float64 }
					Memory struct {
						Total     uint64 `json:"total_bytes"`
						Available uint64 `json:"available_bytes"`
					}
				}
			}
			if json.Unmarshal(body, &m) != nil || m.Host == nil || m.Host.Memory.Total == 0 {
				continue
			}
			h := d.history[alias]
			if h == nil {
				h = &series{}
				d.history[alias] = h
			}
			h.Time = appendCapped(h.Time, s.Polled.Unix())
			h.CPU = appendCapped(h.CPU, m.Host.CPU.Utilization)
			h.Mem = appendCapped(h.Mem, 1-float64(m.Host.Memory.Available)/float64(m.Host.Memory.Total))
		}
	}
	s.History = d.history
	data, err := json.Marshal(s)
	if err != nil {
		log.Print(err)
		return
	}
	d.latest = data
	d.last = &s
	for client := range d.clients {
		select {
		case client <- data:
		default: // a slow reader skips a snapshot
		}
	}
}

func appendCapped[T any](values []T, v T) []T {
	values = append(values, v)
	if len(values) > historyLength {
		values = values[len(values)-historyLength:]
	}
	return values
}

func (d *dashboard) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	data := d.latest
	d.mu.Unlock()
	if data == nil {
		http.Error(w, "first poll still running", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

func (d *dashboard) serveEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	client := make(chan []byte, 1)
	d.mu.Lock()
	d.clients[client] = struct{}{}
	if d.latest != nil {
		client <- d.latest
	}
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.clients, client)
		d.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	keepalive := time.NewTicker(30 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case data := <-client:
			fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", data)
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
		}
		flusher.Flush()
	}
}
