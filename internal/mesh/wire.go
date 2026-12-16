package mesh

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"time"
)

const (
	setupTimeout    = 12 * time.Second
	maxHeader       = 4096
	udpProtocol     = "/gomesh/udp/1"
	statusProtocol  = "/gomesh/status/1"
	tcpProtocol     = "/gomesh/tcp/1"
	serviceProtocol = "/gomesh/service/1"
)

type request struct {
	UDP     bool   `json:"udp,omitempty"`
	Port    uint16 `json:"port,omitempty"`
	Service string `json:"service,omitempty"`
	// Host is the destination of an exit service session (with Port): a
	// name or IP that the exit node resolves and dials itself.
	Host string `json:"host,omitempty"`
}

type response struct {
	Code string `json:"code"`
}

const (
	okCode        = "OK"
	deniedCode    = "DENIED"
	noServiceCode = "NO_SUCH_SERVICE"
	refusedCode   = "CONNECT_REFUSED"
	// unreachableCode: an exit node could not resolve or reach the host.
	unreachableCode = "HOST_UNREACHABLE"
)

type byteReader struct{ io.Reader }

func (r byteReader) ReadByte() (byte, error) {
	var b [1]byte
	_, err := io.ReadFull(r.Reader, b[:])
	return b[0], err
}

func readHeader(r io.Reader, v any) error {
	size, err := binary.ReadUvarint(byteReader{r})
	if err != nil {
		return err
	}
	if size > maxHeader {
		return errors.New("header exceeds 4 KiB")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func writeHeader(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data) > maxHeader {
		return errors.New("header exceeds 4 KiB")
	}
	frame := binary.AppendUvarint(nil, uint64(len(data)))
	_, err = w.Write(append(frame, data...))
	return err
}

type duplex interface {
	io.ReadWriteCloser
	CloseWrite() error
}

type sessionStream interface {
	duplex
	Reset() error
	SetDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

func bridge(a, b duplex, abort func()) error {
	results := make(chan error, 2)
	copyHalf := func(dst, src duplex) {
		_, err := io.Copy(dst, src)
		if err == nil {
			err = dst.CloseWrite()
		}
		results <- err
	}
	go copyHalf(a, b)
	go copyHalf(b, a)
	first := <-results
	if first != nil {
		abort()
	}
	second := <-results
	return errors.Join(first, second)
}
