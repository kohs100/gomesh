package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"gomesh/internal/hostinfo"
)

// /metrics: the latest poll in the Prometheus text format, so a
// Prometheus on this host (or reaching it the way the page is reached)
// keeps the history and alerting the page does not. Values are as of the
// last poll; nothing is fetched per scrape. Counters reset when the node's
// daemon restarts, which rate() handles.

type promStatus struct {
	Version        string `json:"version"`
	ActiveSessions []int  `json:"active_sessions_by_hop_count"`
	Revision       uint64 `json:"registry_revision"`
	Connections    []struct {
		Peer      string `json:"peer"`
		Mode      string `json:"mode"`
		Transport string `json:"transport"`
	} `json:"connections"`
	Reservations map[string]any `json:"reservations"`
	Relay        *struct {
		Active  int       `json:"active_sessions"`
		Pending int       `json:"pending_sessions"`
		Bytes   [2]uint64 `json:"forwarded_bytes_by_direction"`
	} `json:"relay"`
}

type promMetrics struct {
	CPUSeconds float64 `json:"cpu_seconds"`
	Memory     uint64  `json:"go_memory_bytes"`
	Services   map[string]struct {
		Active int64 `json:"active"`
	} `json:"services"`
	Routes       []uint64       `json:"sessions_by_hop_count"`
	DCUtROK      uint64         `json:"dcutr_success"`
	DCUtRFailed  uint64         `json:"dcutr_failure"`
	FwdPunchOK   uint64         `json:"fwd_punch_success"`
	FwdPunchFail uint64         `json:"fwd_punch_failure"`
	Host         *hostinfo.Host `json:"host"`
}

// promWriter groups samples by metric family, as the format requires.
type promWriter struct {
	order    []string
	families map[string]*promFamily
}

type promFamily struct {
	help, kind string
	lines      []string
}

func (p *promWriter) add(name, kind, help string, value float64, labels ...string) {
	f := p.families[name]
	if f == nil {
		f = &promFamily{help: help, kind: kind}
		p.families[name] = f
		p.order = append(p.order, name)
	}
	var b strings.Builder
	b.WriteString(name)
	if len(labels) > 0 {
		b.WriteByte('{')
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(labels[i])
			b.WriteString(`="`)
			b.WriteString(promEscape(labels[i+1]))
			b.WriteByte('"')
		}
		b.WriteByte('}')
	}
	b.WriteByte(' ')
	b.WriteString(promFloat(value))
	f.lines = append(f.lines, b.String())
}

func (p *promWriter) writeTo(w io.Writer) {
	for _, name := range p.order {
		f := p.families[name]
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, f.help, name, f.kind)
		for _, line := range f.lines {
			io.WriteString(w, line+"\n")
		}
	}
}

func promEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func promFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func bool01(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (d *dashboard) serveMetrics(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	s := d.last
	d.mu.Unlock()
	if s == nil {
		http.Error(w, "first poll still running", http.StatusServiceUnavailable)
		return
	}
	p := renderProm(s)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	p.writeTo(w)
}

func renderProm(s *snapshot) *promWriter {
	p := &promWriter{families: make(map[string]*promFamily)}
	p.add("gomesh_dash_poll_timestamp_seconds", "gauge", "When the dashboard last polled the daemon.", float64(s.Polled.UnixMilli())/1000)
	p.add("gomesh_dash_poll_duration_seconds", "gauge", "How long the last poll took.", s.Took)
	p.add("gomesh_dash_poll_ok", "gauge", "1 if the last poll had no error reading the registry, status or metrics.", bool01(s.Error == ""))
	if s.Registry == nil {
		return p
	}
	reg := s.Registry
	p.add("gomesh_registry_revision", "gauge", "Registry revision the dashboard's daemon uses.", float64(reg.Revision))
	if !reg.LastSuccess.IsZero() {
		p.add("gomesh_registry_last_success_timestamp_seconds", "gauge", "Last successful registry fetch by the dashboard's daemon.", float64(reg.LastSuccess.Unix()))
	}
	aliasOf := make(map[string]string)
	for _, n := range reg.Nodes {
		aliasOf[n.PeerID] = n.Alias
	}
	alias := func(id string) string {
		if a, ok := aliasOf[id]; ok {
			return a
		}
		return id
	}
	noDaemon := make(map[string]bool)
	for _, a := range s.NoDaemon {
		noDaemon[a] = true
	}
	for _, n := range reg.Nodes {
		node := n.Alias
		var st promStatus
		var statusOK bool
		if s.Status != nil {
			if body, ok := s.Status.Nodes[node]; ok {
				statusOK = json.Unmarshal(body, &st) == nil
			}
		}
		p.add("gomesh_node_info", "gauge", "Registry entry of each node; version is empty until the node answers.", 1,
			"node", node, "relay", strconv.FormatBool(n.Relay), "tags", strings.Join(n.Tags, ","), "version", st.Version)
		if noDaemon[node] {
			continue // expected not to answer (-expect-down)
		}
		p.add("gomesh_node_up", "gauge", "1 if the node answered status in the last poll.", bool01(statusOK), "node", node)
		var m promMetrics
		var metricsOK bool
		if s.Metrics != nil {
			if body, ok := s.Metrics.Nodes[node]; ok {
				metricsOK = json.Unmarshal(body, &m) == nil
			}
		}
		p.add("gomesh_node_metrics_up", "gauge", "1 if the node answered metrics in the last poll (needs an inbound rule listing metrics).", bool01(metricsOK), "node", node)
		if statusOK {
			renderStatus(p, node, &st, alias)
		}
		if metricsOK {
			renderMetrics(p, node, &m)
		}
	}
	return p
}

func renderStatus(p *promWriter, node string, st *promStatus, alias func(string) string) {
	p.add("gomesh_node_registry_revision", "gauge", "Registry revision each node uses.", float64(st.Revision), "node", node)
	for hops, n := range st.ActiveSessions {
		p.add("gomesh_node_active_sessions", "gauge", "Open sessions by relay hop count (0 = direct).", float64(n), "node", node, "hops", strconv.Itoa(hops))
	}
	type key struct{ peer, mode, transport string }
	conns := make(map[key]int)
	for _, c := range st.Connections {
		conns[key{alias(c.Peer), c.Mode, c.Transport}]++
	}
	keys := make([]key, 0, len(conns))
	for k := range conns {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int {
		return strings.Compare(a.peer+a.mode+a.transport, b.peer+b.mode+b.transport)
	})
	for _, k := range keys {
		p.add("gomesh_node_connections", "gauge", "Connections a node reports to each peer.", float64(conns[k]),
			"node", node, "peer", k.peer, "mode", k.mode, "transport", k.transport)
	}
	relays := make([]string, 0, len(st.Reservations))
	for id := range st.Reservations {
		relays = append(relays, alias(id))
	}
	slices.Sort(relays)
	for _, relay := range relays {
		p.add("gomesh_node_reservation", "gauge", "1 for each relay a node holds a reservation on.", 1, "node", node, "relay", relay)
	}
	if st.Relay != nil {
		p.add("gomesh_relay_active_sessions", "gauge", "Sessions a relay is forwarding.", float64(st.Relay.Active), "node", node)
		p.add("gomesh_relay_pending_sessions", "gauge", "Sessions a relay is setting up.", float64(st.Relay.Pending), "node", node)
		// Counted as written: [0] into the stream from the session's
		// opener (replies), [1] into the stream toward its target.
		for i, dir := range []string{"to_opener", "to_target"} {
			p.add("gomesh_relay_forwarded_bytes_total", "counter", "Bytes a relay forwarded, by which end of the session they went to.", float64(st.Relay.Bytes[i]), "node", node, "direction", dir)
		}
	}
}

func renderMetrics(p *promWriter, node string, m *promMetrics) {
	p.add("gomesh_process_cpu_seconds_total", "counter", "CPU time of the daemon process.", m.CPUSeconds, "node", node)
	p.add("gomesh_process_memory_bytes", "gauge", "Memory the daemon's Go runtime holds from the OS.", float64(m.Memory), "node", node)
	services := make([]string, 0, len(m.Services))
	for name := range m.Services {
		services = append(services, name)
	}
	slices.Sort(services)
	for _, name := range services {
		p.add("gomesh_service_active_sessions", "gauge", "Open sessions into each local service.", float64(m.Services[name].Active), "node", node, "service", name)
	}
	for hops, n := range m.Routes {
		p.add("gomesh_sessions_opened_total", "counter", "Sessions this node opened, by relay hop count of the route taken (0 = direct).", float64(n), "node", node, "hops", strconv.Itoa(hops))
	}
	p.add("gomesh_dcutr_total", "counter", "Hole punches through a relay circuit (DCUtR).", float64(m.DCUtROK), "node", node, "result", "success")
	p.add("gomesh_dcutr_total", "counter", "", float64(m.DCUtRFailed), "node", node, "result", "failure")
	p.add("gomesh_fwd_punch_total", "counter", "Hole punches signaled through a forwarding path.", float64(m.FwdPunchOK), "node", node, "result", "success")
	p.add("gomesh_fwd_punch_total", "counter", "", float64(m.FwdPunchFail), "node", node, "result", "failure")
	if m.Host != nil {
		renderHost(p, node, m.Host)
	}
}

func renderHost(p *promWriter, node string, h *hostinfo.Host) {
	p.add("gomesh_host_info", "gauge", "Host description.", 1, "node", node,
		"hostname", h.Hostname, "os", h.OS, "kernel", h.Kernel, "arch", h.Arch, "cpu_model", h.CPU.Model)
	p.add("gomesh_host_sample_timestamp_seconds", "gauge", "When the node sampled its host data.", float64(h.Sampled.Unix()), "node", node)
	p.add("gomesh_host_uptime_seconds", "gauge", "Host uptime.", float64(h.Uptime), "node", node)
	p.add("gomesh_host_collection_errors", "gauge", "Parts of the host data the node failed to collect.", float64(len(h.Errors)), "node", node)
	p.add("gomesh_host_cpus", "gauge", "Logical CPUs.", float64(h.CPU.Count), "node", node)
	p.add("gomesh_host_cpu_seconds_total", "counter", "CPU time since boot, summed over CPUs; idle includes iowait.", h.CPU.BusySeconds, "node", node, "mode", "busy")
	p.add("gomesh_host_cpu_seconds_total", "counter", "", h.CPU.IdleSeconds, "node", node, "mode", "idle")
	for i, period := range []string{"1m", "5m", "15m"} {
		p.add("gomesh_host_load_average", "gauge", "Load average.", h.CPU.Load[i], "node", node, "period", period)
	}
	p.add("gomesh_host_memory_total_bytes", "gauge", "Physical memory.", float64(h.Memory.Total), "node", node)
	p.add("gomesh_host_memory_available_bytes", "gauge", "Memory available without swapping (MemAvailable).", float64(h.Memory.Available), "node", node)
	p.add("gomesh_host_swap_total_bytes", "gauge", "Swap size.", float64(h.Memory.SwapTotal), "node", node)
	p.add("gomesh_host_swap_free_bytes", "gauge", "Unused swap.", float64(h.Memory.SwapFree), "node", node)
	p.add("gomesh_host_oom_kills_total", "counter", "Processes the kernel killed for lack of memory.", float64(h.OOMKills), "node", node)
	for _, f := range h.Filesystems {
		l := []string{"node", node, "mount", f.Mount, "fstype", f.Type, "source", f.Source}
		p.add("gomesh_host_filesystem_size_bytes", "gauge", "Filesystem size.", float64(f.Total), l...)
		p.add("gomesh_host_filesystem_used_bytes", "gauge", "Filesystem space used.", float64(f.Used), l...)
		p.add("gomesh_host_filesystem_avail_bytes", "gauge", "Filesystem space available to unprivileged users.", float64(f.Available), l...)
	}
	for _, i := range h.Interfaces {
		l := []string{"node", node, "interface", i.Name}
		p.add("gomesh_host_network_receive_bytes_total", "counter", "Bytes received.", float64(i.RxBytes), l...)
		p.add("gomesh_host_network_transmit_bytes_total", "counter", "Bytes sent.", float64(i.TxBytes), l...)
		p.add("gomesh_host_network_receive_errors_total", "counter", "Receive errors.", float64(i.RxErrors), l...)
		p.add("gomesh_host_network_transmit_errors_total", "counter", "Transmit errors.", float64(i.TxErrors), l...)
		p.add("gomesh_host_network_receive_drops_total", "counter", "Received packets dropped.", float64(i.RxDrops), l...)
		p.add("gomesh_host_network_transmit_drops_total", "counter", "Packets dropped on send.", float64(i.TxDrops), l...)
	}
	for _, d := range h.Disks {
		l := []string{"node", node, "device", d.Name, "label", d.Label}
		p.add("gomesh_host_disk_read_bytes_total", "counter", "Bytes read from the block device.", float64(d.ReadBytes), l...)
		p.add("gomesh_host_disk_written_bytes_total", "counter", "Bytes written to the block device.", float64(d.WriteBytes), l...)
		p.add("gomesh_host_disk_io_time_seconds_total", "counter", "Time the device had I/O in flight; rate() is utilization.", d.BusySeconds, l...)
	}
	for _, a := range h.MD {
		l := []string{"node", node, "array", a.Name, "level", a.Level, "state", a.State}
		p.add("gomesh_host_md_degraded", "gauge", "1 if the md array is missing a member.", bool01(a.Degraded), l...)
		p.add("gomesh_host_md_syncing", "gauge", "1 while the md array resyncs, recovers or checks.", bool01(a.Action != ""), l...)
	}
	for _, z := range h.ZFS {
		p.add("gomesh_host_zfs_pool_healthy", "gauge", "1 if the ZFS pool is ONLINE.", bool01(z.Health == "ONLINE"), "node", node, "pool", z.Name, "health", z.Health)
		if z.Size > 0 {
			l := []string{"node", node, "pool", z.Name}
			p.add("gomesh_host_zfs_pool_size_bytes", "gauge", "Pool raw size.", float64(z.Size), l...)
			p.add("gomesh_host_zfs_pool_allocated_bytes", "gauge", "Pool raw space allocated.", float64(z.Alloc), l...)
			p.add("gomesh_host_zfs_pool_fragmentation_ratio", "gauge", "Free-space fragmentation, 0..1.", float64(z.Frag)/100, l...)
		}
		for _, dev := range z.Devices {
			l := []string{"node", node, "pool", z.Name, "device", dev.Name, "state", dev.State}
			p.add("gomesh_host_zfs_device_errors", "gauge", "Errors zpool status shows for a device (cleared by zpool clear).", float64(dev.Read), append(l, "kind", "read")...)
			p.add("gomesh_host_zfs_device_errors", "gauge", "", float64(dev.Write), append(l, "kind", "write")...)
			p.add("gomesh_host_zfs_device_errors", "gauge", "", float64(dev.Cksum), append(l, "kind", "checksum")...)
		}
	}
}
