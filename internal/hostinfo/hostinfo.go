// Package hostinfo samples the host a daemon runs on, for the metrics
// service: CPU, memory, filesystems, network, disks, md RAID and ZFS pools.
// Everything comes from files and commands an unprivileged user can read.
package hostinfo

import (
	"context"
	"sync"
	"time"
)

const (
	// Interval between samples; rates are averages over one interval.
	Interval = 15 * time.Second
	// zfsInterval: zpool runs as a child process, so less often.
	zfsInterval   = time.Minute
	maxMounts     = 64
	maxInterfaces = 32
	maxDisks      = 64
)

type Host struct {
	Sampled     time.Time    `json:"sampled"`
	Hostname    string       `json:"hostname"`
	OS          string       `json:"os"`
	Kernel      string       `json:"kernel"`
	Arch        string       `json:"arch"`
	Uptime      int64        `json:"uptime_seconds"`
	CPU         CPU          `json:"cpu"`
	Memory      Memory       `json:"memory"`
	OOMKills    uint64       `json:"oom_kills"`
	Filesystems []Filesystem `json:"filesystems,omitempty"`
	Interfaces  []Interface  `json:"interfaces,omitempty"`
	Disks       []Disk       `json:"disks,omitempty"`
	MD          []MDArray    `json:"md_arrays,omitempty"`
	ZFS         []ZPool      `json:"zfs_pools,omitempty"`
	Errors      []string     `json:"errors,omitempty"`
}

type CPU struct {
	Model string  `json:"model,omitempty"`
	Count int     `json:"count"`
	Util  float64 `json:"utilization"` // 0..1 over the last interval
	// Cumulative CPU time since boot, summed over all CPUs; idle includes
	// iowait. For rate() in a time-series store.
	BusySeconds float64    `json:"busy_seconds"`
	IdleSeconds float64    `json:"idle_seconds"`
	Load        [3]float64 `json:"load_average"`
}

type Memory struct {
	Total     uint64 `json:"total_bytes"`
	Available uint64 `json:"available_bytes"`
	SwapTotal uint64 `json:"swap_total_bytes"`
	SwapFree  uint64 `json:"swap_free_bytes"`
}

type Filesystem struct {
	Mount     string `json:"mount"`
	Type      string `json:"type"`
	Source    string `json:"source"`
	Total     uint64 `json:"total_bytes"`
	Used      uint64 `json:"used_bytes"`
	Available uint64 `json:"available_bytes"`
}

type Interface struct {
	Name     string  `json:"name"`
	RxBytes  uint64  `json:"rx_bytes"`
	TxBytes  uint64  `json:"tx_bytes"`
	RxRate   float64 `json:"rx_bytes_per_second"`
	TxRate   float64 `json:"tx_bytes_per_second"`
	RxErrors uint64  `json:"rx_errors"`
	TxErrors uint64  `json:"tx_errors"`
	RxDrops  uint64  `json:"rx_drops"`
	TxDrops  uint64  `json:"tx_drops"`
}

type Disk struct {
	Name      string  `json:"name"`
	Label     string  `json:"label,omitempty"` // device-mapper name
	ReadRate  float64 `json:"read_bytes_per_second"`
	WriteRate float64 `json:"write_bytes_per_second"`
	Busy      float64 `json:"busy"` // 0..1, share of the interval with I/O in flight
	// Cumulative since boot.
	ReadBytes   uint64  `json:"read_bytes"`
	WriteBytes  uint64  `json:"write_bytes"`
	BusySeconds float64 `json:"busy_seconds"` // time with I/O in flight
}

type MDArray struct {
	Name     string `json:"name"`
	State    string `json:"state"` // active, inactive, ...
	Level    string `json:"level,omitempty"`
	Devices  string `json:"devices,omitempty"` // [present/expected]
	Status   string `json:"status,omitempty"`  // [UU], _ for a missing member
	Degraded bool   `json:"degraded"`
	Action   string `json:"action,omitempty"` // resync/recovery/check progress
}

type ZPool struct {
	Name     string    `json:"name"`
	Health   string    `json:"health"`
	Size     uint64    `json:"size_bytes,omitempty"`
	Alloc    uint64    `json:"allocated_bytes,omitempty"`
	Free     uint64    `json:"free_bytes,omitempty"`
	Frag     int       `json:"fragmentation_percent,omitempty"`
	Capacity int       `json:"capacity_percent,omitempty"`
	Status   string    `json:"status,omitempty"`
	Scan     string    `json:"scan,omitempty"`
	Errors   string    `json:"errors,omitempty"`
	Devices  []ZDevice `json:"devices,omitempty"`
}

type ZDevice struct {
	Name  string `json:"name"`
	Depth int    `json:"depth"` // 0 = the pool's root vdev
	State string `json:"state,omitempty"`
	Read  uint64 `json:"read_errors"`
	Write uint64 `json:"write_errors"`
	Cksum uint64 `json:"checksum_errors"`
	Note  string `json:"note,omitempty"`
}

// Sampler keeps the latest sample; Snapshot never blocks on collection.
type Sampler struct {
	mu   sync.Mutex
	last Host
	prev counters
	zfs  []ZPool
	zerr string
	zat  time.Time
}

// Run samples now and every Interval until ctx ends.
func (s *Sampler) Run(ctx context.Context) {
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	for {
		s.sample(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Snapshot returns the latest sample. Its slices are never modified later.
func (s *Sampler) Snapshot() Host {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *Sampler) sample(ctx context.Context) {
	now := time.Now()
	refreshZFS := s.zat.IsZero() || now.Sub(s.zat) >= zfsInterval
	if refreshZFS {
		pools, err := readZFS(ctx)
		s.zfs, s.zerr, s.zat = pools, "", now
		if err != nil {
			s.zerr = "zfs: " + err.Error()
		}
	}
	host, next := collect(now, s.prev)
	s.prev = next
	host.ZFS = s.zfs
	if s.zerr != "" {
		host.Errors = append(host.Errors, s.zerr)
	}
	s.mu.Lock()
	s.last = host
	s.mu.Unlock()
}
