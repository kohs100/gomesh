package mesh

import (
	"context"
	"runtime"
	"runtime/debug"
	"syscall"
	"time"

	"gomesh/internal/hostinfo"
	"gomesh/internal/registry"
)

const (
	statusService = "status"
	// metricsService is built in like status, but needs an inbound rule
	// listing it: it shows the host and who talks through this node.
	metricsService = "metrics"
)

// nodeMetrics is the metrics service's answer, for dashboards.
type nodeMetrics struct {
	CPUSecs        float64                  `json:"cpu_seconds"`
	Memory         uint64                   `json:"go_memory_bytes"`
	Services       map[string]serviceStatus `json:"services"`
	Forwarded      []registry.SessionView   `json:"forwarded_sessions,omitempty"`
	Truncated      bool                     `json:"truncated,omitempty"`
	RouteCounts    []uint64                 `json:"sessions_by_hop_count"`
	PunchSuccess   uint64                   `json:"dcutr_success"`
	PunchFailure   uint64                   `json:"dcutr_failure"`
	FwdPunchOK     uint64                   `json:"fwd_punch_success"`
	FwdPunchFailed uint64                   `json:"fwd_punch_failure"`
	Host           *hostinfo.Host           `json:"host,omitempty"`
}

func (n *Node) metrics() nodeMetrics {
	m := nodeMetrics{Services: make(map[string]serviceStatus)}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	m.Memory = memory.Sys
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		m.CPUSecs = float64(usage.Utime.Nano()+usage.Stime.Nano()) / float64(time.Second)
	}
	for _, svc := range n.config.Services {
		state := serviceStatus{State: "configured", Active: n.observability.services[svc.Name].Load()}
		if state.Active > 0 {
			state.State = "running"
		}
		m.Services[svc.Name] = state
	}
	_, m.Forwarded, m.Truncated = n.registry.SessionStatus(256)
	for i := range n.observability.routes {
		m.RouteCounts = append(m.RouteCounts, n.observability.routes[i].Load())
	}
	m.RouteCounts = trimCounts(m.RouteCounts)
	m.PunchSuccess = n.observability.punchSuccess.Load()
	m.PunchFailure = n.observability.punchFailure.Load()
	m.FwdPunchOK = n.observability.fwdPunchSuccess.Load()
	m.FwdPunchFailed = n.observability.fwdPunchFailure.Load()
	if host := n.hostSampler.Snapshot(); !host.Sampled.IsZero() {
		m.Host = &host
	}
	return m
}

func (n *Node) queryMetrics(ctx context.Context, alias string) (nodeMetrics, error) {
	return queryReport(ctx, n, alias, metricsService, n.metrics)
}

// buildVersion is the VCS revision the binary was built from (with
// "-dirty" for uncommitted changes), or the module version.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	var revision, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if revision == "" {
		return info.Main.Version
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if modified == "true" {
		revision += "-dirty"
	}
	return revision
}
