package mesh

import (
	"net"
	"os"
	"syscall"
	"time"

	"github.com/libp2p/go-libp2p/core/protocol"
)

// selfStream is a session to this node itself, for example a connection
// to its own overlay address through the TUN listener. It is one end of a
// socket pair whose other end runs the normal target-side session code,
// so admission, revoke and the session index treat it like any other.
type selfStream struct{ *net.UnixConn }

func (s selfStream) Reset() error { return s.Close() }

func (n *Node) openSelf(proto protocol.ID, local bool) (sessionStream, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var ends [2]*net.UnixConn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "gomesh-self")
		conn, err := net.FileConn(f)
		f.Close()
		if err != nil {
			for _, end := range ends[:i] {
				end.Close()
			}
			for _, rest := range fds[i+1:] {
				syscall.Close(rest)
			}
			return nil, err
		}
		ends[i] = conn.(*net.UnixConn)
	}
	server := selfStream{ends[1]}
	deadline := time.Now().Add(setupTimeout)
	server.SetDeadline(deadline)
	go func() {
		defer server.Close()
		n.serveSession(server, proto, n.host.ID(), nil, deadline, local)
	}()
	return selfStream{ends[0]}, nil
}
