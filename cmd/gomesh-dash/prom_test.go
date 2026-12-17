package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"gomesh/internal/hostinfo"
)

func TestPromOutputParses(t *testing.T) {
	host := hostinfo.Host{
		Sampled: time.Unix(1700000000, 0), Hostname: `odd "host"\name`, Arch: "amd64",
		CPU:         hostinfo.CPU{Count: 4, BusySeconds: 12.5, IdleSeconds: 100, Load: [3]float64{0.1, 0.2, 0.3}},
		Memory:      hostinfo.Memory{Total: 8 << 30, Available: 4 << 30},
		Filesystems: []hostinfo.Filesystem{{Mount: "/", Type: "ext4", Source: "/dev/sda1", Total: 100, Used: 40, Available: 60}},
		Interfaces:  []hostinfo.Interface{{Name: "eth0", RxBytes: 10, TxBytes: 20}},
		Disks:       []hostinfo.Disk{{Name: "sda", ReadBytes: 512, WriteBytes: 1024, BusySeconds: 1.5}},
		MD:          []hostinfo.MDArray{{Name: "md0", State: "active", Level: "raid1", Degraded: true}},
		ZFS: []hostinfo.ZPool{{Name: "tank", Health: "DEGRADED", Size: 1000, Alloc: 400, Frag: 7,
			Devices: []hostinfo.ZDevice{{Name: "tank", State: "DEGRADED"}, {Name: "sdb", Depth: 2, State: "FAULTED", Cksum: 3}}}},
	}
	raw := func(v any) json.RawMessage {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	s := &snapshot{
		Polled: time.Unix(1700000005, 0), Took: 0.5, NoDaemon: []string{"nas"},
		Registry: &registryView{Revision: 5, LastSuccess: time.Unix(1700000000, 0), Nodes: []registryNode{
			{Alias: "a", PeerID: "PA", Relay: true, Tags: []string{"owned", "vps"}},
			{Alias: "b", PeerID: "PB"},
			{Alias: "c", PeerID: "PC"},
			{Alias: "nas", PeerID: "PN"},
		}},
		Status: &report{Nodes: map[string]json.RawMessage{
			"a": raw(map[string]any{"version": "abc", "registry_revision": 5, "active_sessions_by_hop_count": []int{1, 2},
				"connections": []map[string]string{
					{"peer": "PB", "mode": "direct", "transport": "tcp"},
					{"peer": "PB", "mode": "direct", "transport": "tcp"},
					{"peer": "PC", "mode": "direct", "transport": "quic"},
				},
				"relay": map[string]any{"active_sessions": 1, "pending_sessions": 0, "forwarded_bytes_by_direction": []uint64{100, 200}}}),
			"b": raw(map[string]any{"version": "abc", "registry_revision": 4, "reservations": map[string]string{"PA": "2026-01-01T00:00:00Z"}}),
		}},
		Metrics: &report{Nodes: map[string]json.RawMessage{
			"a": raw(map[string]any{"cpu_seconds": 3.5, "go_memory_bytes": 1 << 20, "dcutr_success": 2, "fwd_punch_failure": 1,
				"sessions_by_hop_count": []uint64{5, 1}, "services": map[string]any{"metrics": map[string]any{"state": "configured", "active": 0}},
				"host": host}),
		}},
	}
	var out bytes.Buffer
	renderProm(s).writeTo(&out)
	text := out.String()
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(text))
	if err != nil {
		t.Fatalf("output does not parse: %v\n%s", err, text)
	}
	value := func(name string, labels map[string]string) (float64, bool) {
		f := families[name]
		if f == nil {
			return 0, false
		}
	next:
		for _, m := range f.Metric {
			got := make(map[string]string)
			for _, l := range m.Label {
				got[l.GetName()] = l.GetValue()
			}
			for k, v := range labels {
				if got[k] != v {
					continue next
				}
			}
			switch {
			case m.Gauge != nil:
				return m.Gauge.GetValue(), true
			case m.Counter != nil:
				return m.Counter.GetValue(), true
			}
		}
		return 0, false
	}
	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"gomesh_node_up", map[string]string{"node": "a"}, 1},
		{"gomesh_node_up", map[string]string{"node": "c"}, 0},
		{"gomesh_node_metrics_up", map[string]string{"node": "b"}, 0},
		{"gomesh_node_connections", map[string]string{"node": "a", "peer": "b", "transport": "tcp"}, 2},
		{"gomesh_node_connections", map[string]string{"node": "a", "peer": "c", "transport": "quic"}, 1},
		{"gomesh_node_reservation", map[string]string{"node": "b", "relay": "a"}, 1},
		{"gomesh_node_registry_revision", map[string]string{"node": "b"}, 4},
		{"gomesh_relay_forwarded_bytes_total", map[string]string{"node": "a", "direction": "to_target"}, 200},
		{"gomesh_dcutr_total", map[string]string{"node": "a", "result": "success"}, 2},
		{"gomesh_sessions_opened_total", map[string]string{"node": "a", "hops": "1"}, 1},
		{"gomesh_host_cpu_seconds_total", map[string]string{"node": "a", "mode": "busy"}, 12.5},
		{"gomesh_host_info", map[string]string{"node": "a", "hostname": `odd "host"\name`}, 1},
		{"gomesh_host_filesystem_avail_bytes", map[string]string{"mount": "/"}, 60},
		{"gomesh_host_disk_io_time_seconds_total", map[string]string{"device": "sda"}, 1.5},
		{"gomesh_host_md_degraded", map[string]string{"array": "md0"}, 1},
		{"gomesh_host_zfs_pool_healthy", map[string]string{"pool": "tank"}, 0},
		{"gomesh_host_zfs_pool_fragmentation_ratio", map[string]string{"pool": "tank"}, 0.07},
		{"gomesh_host_zfs_device_errors", map[string]string{"device": "sdb", "kind": "checksum"}, 3},
	} {
		got, ok := value(c.name, c.labels)
		if !ok || got != c.want {
			t.Errorf("%s%v = %v (found %v), want %v", c.name, c.labels, got, ok, c.want)
		}
	}
	if _, ok := value("gomesh_node_up", map[string]string{"node": "nas"}); ok {
		t.Error("a node expected down has gomesh_node_up")
	}
	if f := families["gomesh_dcutr_total"]; f == nil || f.GetType().String() != "COUNTER" {
		t.Errorf("gomesh_dcutr_total type: %v", f.GetType())
	}
	for name := range families {
		if !model.LegacyValidation.IsValidMetricName(name) {
			t.Errorf("invalid metric name %q", name)
		}
	}
}
