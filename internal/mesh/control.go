package mesh

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

type controlRequest struct {
	Status  bool   `json:"status,omitempty"`
	All     bool   `json:"all,omitempty"`
	Alias   string `json:"alias"`
	Service string `json:"service"`
}

func (n *Node) ServeControl(ctx context.Context) error {
	name := n.config.Control.Group
	if name == "" {
		name = "gomesh"
	}
	group, err := user.LookupGroup(name)
	if err != nil {
		return fmt.Errorf("lookup control socket group: %w", err)
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return err
	}
	return n.serveControl(ctx, gid)
}

func (n *Node) serveControl(ctx context.Context, gid int) error {
	path := n.config.Control.Socket
	lock, err := lockControlSocket(ctx, path)
	if err != nil {
		return err
	}
	defer lock.Close()
	dir, err := os.MkdirTemp(filepath.Dir(path), ".gm-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	staged := filepath.Join(dir, "socket")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: staged, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chown(staged, -1, gid); err != nil {
		return err
	}
	if err := os.Chmod(staged, 0660); err != nil {
		return err
	}
	info, err := os.Stat(staged)
	if err != nil {
		return err
	}
	if err := os.Link(staged, path); err != nil {
		return err
	}
	defer func() {
		if current, err := os.Lstat(path); err == nil && os.SameFile(info, current) {
			os.Remove(path)
		}
	}()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	var delay time.Duration
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if retryAccept(ctx, "control socket", err, &delay) {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		delay = 0
		go n.handleControl(ctx, conn)
	}
}

func lockControlSocket(ctx context.Context, path string) (*os.File, error) {
	fd, err := unix.Open(path+".lock", unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), path+".lock")
	success := false
	defer func() {
		if !success {
			lock.Close()
		}
	}()
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("control socket path is occupied: %s", path)
		}
		d := net.Dialer{Timeout: time.Second}
		conn, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("control socket is already serving: %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		current, err := os.Lstat(path)
		if err != nil || !os.SameFile(current, info) {
			return nil, fmt.Errorf("control socket changed: %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	success = true
	return lock, nil
}

type controlReply struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

func (n *Node) handleControl(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(setupTimeout + time.Second))
	var req controlRequest
	if err := readHeader(conn, &req); err != nil {
		return
	}
	if req.Status {
		conn.SetDeadline(time.Now().Add(60 * time.Second))
		ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
		defer cancel()
		n.statusControl(ctx, conn, req)
		return
	}
	if req.Alias == "" || req.Service == "" {
		writeHeader(conn, controlReply{Code: "BAD_REQUEST"})
		return
	}
	stream, release, err := n.open(ctx, req.Alias, request{Service: req.Service})
	if err != nil {
		// Only the destination's own verdicts keep their code. Everything
		// else (NO_ROUTE, TARGET_NOT_CONNECTED, RELAY_OVERLOADED, ...) means
		// no path was set up and maps to PATH_FAILED, with the detail kept.
		var status sessionError
		if errors.As(err, &status) && (status == deniedCode || status == noServiceCode || status == refusedCode) {
			writeHeader(conn, controlReply{Code: string(status)})
		} else {
			writeHeader(conn, controlReply{Code: "PATH_FAILED", Message: err.Error()})
		}
		return
	}
	defer release()
	defer stream.Close()
	if writeHeader(conn, controlReply{Code: okCode}) != nil {
		stream.Reset()
		return
	}
	conn.SetDeadline(time.Time{})
	go func() {
		if _, err := io.Copy(stream, conn); err != nil || stream.CloseWrite() != nil {
			stream.Reset()
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		count, err := stream.Read(buf)
		if count > 0 {
			var size [2]byte
			binary.BigEndian.PutUint16(size[:], uint16(count))
			if _, err := conn.Write(size[:]); err != nil {
				stream.Reset()
				return
			}
			if _, err := conn.Write(buf[:count]); err != nil {
				stream.Reset()
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				conn.Write([]byte{0, 0, 0})
			} else {
				conn.Write([]byte{0, 0, 1})
			}
			return
		}
	}
}

type DialError struct {
	Code    string
	Message string
}

func (e *DialError) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

func DialService(ctx context.Context, socket, alias, service string, in io.Reader, out io.Writer) error {
	dialer := net.Dialer{Timeout: setupTimeout}
	raw, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return &DialError{Code: "PATH_FAILED", Message: err.Error()}
	}
	conn := raw.(*net.UnixConn)
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(setupTimeout + 2*time.Second))
	if err := writeHeader(conn, controlRequest{Alias: alias, Service: service}); err != nil {
		return err
	}
	var reply controlReply
	if err := readHeader(conn, &reply); err != nil {
		return err
	}
	if reply.Code != okCode {
		return &DialError{Code: reply.Code, Message: reply.Message}
	}
	conn.SetDeadline(time.Time{})
	go func() {
		if _, err := io.Copy(conn, in); err != nil {
			conn.Close()
			return
		}
		conn.CloseWrite()
	}()
	for {
		var size [2]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return err
		}
		count := int64(binary.BigEndian.Uint16(size[:]))
		if count == 0 {
			var final [1]byte
			if _, err := io.ReadFull(conn, final[:]); err != nil {
				return err
			}
			if final[0] != 0 {
				return &DialError{Code: "RESET"}
			}
			return nil
		}
		if _, err := io.CopyN(out, conn, count); err != nil {
			return err
		}
	}
}

type statusResult struct {
	Nodes    map[string]nodeStatus `json:"nodes"`
	Failures map[string]string     `json:"failures,omitempty"`
}

func (n *Node) statusControl(ctx context.Context, conn *net.UnixConn, req controlRequest) {
	result := statusResult{Nodes: make(map[string]nodeStatus), Failures: make(map[string]string)}
	aliases := []string{req.Alias}
	if req.All {
		n.discover(ctx)
		aliases = n.registry.Snapshot().Aliases()
	}
	var mu sync.Mutex
	parallelItems(ctx, aliases, func(alias string) {
		value, err := n.queryStatus(ctx, alias)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			result.Failures[alias] = err.Error()
		} else {
			// Key by the alias we asked, never by what the node says about itself.
			key := alias
			if key == "" {
				key = n.config.Node.Alias
			}
			result.Nodes[key] = value
		}
	})
	if json.NewEncoder(conn).Encode(result) != nil {
		return
	}
}

func ReadStatus(ctx context.Context, socket, alias string, all bool, out io.Writer) error {
	dialer := net.Dialer{Timeout: setupTimeout}
	conn, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(60 * time.Second))
	if err := writeHeader(conn, controlRequest{Alias: alias, Status: true, All: all}); err != nil {
		return err
	}
	var result statusResult
	if err := json.NewDecoder(io.LimitReader(conn, 32<<20)).Decode(&result); err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(result); err != nil {
		return err
	}
	if !all && len(result.Failures) != 0 {
		return errors.New("status query failed")
	}
	return nil
}
