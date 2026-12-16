//go:build !linux

package hostinfo

import (
	"context"
	"os"
	"runtime"
	"time"
)

type counters struct{}

// collect reports only what is portable; the rest is Linux-only for now.
func collect(now time.Time, _ counters) (Host, counters) {
	h := Host{Sampled: now, OS: runtime.GOOS, Arch: runtime.GOARCH}
	h.Hostname, _ = os.Hostname()
	h.CPU.Count = runtime.NumCPU()
	return h, counters{}
}

func readZFS(context.Context) ([]ZPool, error) { return nil, nil }
