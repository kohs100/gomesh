//go:build linux

package hostinfo

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// counters are the cumulative values rates are computed from.
type counters struct {
	at         time.Time
	cpuTotal   uint64
	cpuIdle    uint64
	interfaces map[string][2]uint64 // rx, tx bytes
	disks      map[string][3]uint64 // sectors read, sectors written, ms busy
}

// Filesystems worth reporting; everything else (proc, tmpfs, overlay,
// network filesystems that could hang statfs) is skipped.
var diskFilesystems = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true,
	"f2fs": true, "vfat": true, "exfat": true, "bcachefs": true, "jfs": true,
}

// Block devices that are not disks.
var virtualDisks = []string{"loop", "ram", "zram", "sr", "fd", "zd", "nbd"}

func collect(now time.Time, prev counters) (Host, counters) {
	h := Host{Sampled: now, Arch: runtime.GOARCH}
	next := counters{at: now}
	fail := func(what string, err error) {
		if err != nil {
			h.Errors = append(h.Errors, what+": "+err.Error())
		}
	}
	h.Hostname, _ = os.Hostname()
	h.OS = osRelease()
	var uts unix.Utsname
	if unix.Uname(&uts) == nil {
		h.Kernel = unix.ByteSliceToString(uts.Release[:])
	}
	if data, err := os.ReadFile("/proc/uptime"); err == nil {
		if f := strings.Fields(string(data)); len(f) > 0 {
			up, _ := strconv.ParseFloat(f[0], 64)
			h.Uptime = int64(up)
		}
	}
	h.CPU.Count = runtime.NumCPU()
	h.CPU.Model = cpuModel()
	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(data))
		for i := 0; i < 3 && i < len(f); i++ {
			h.CPU.Load[i], _ = strconv.ParseFloat(f[i], 64)
		}
	}
	elapsed := now.Sub(prev.at).Seconds()
	if prev.at.IsZero() {
		elapsed = 0
	}
	if data, err := os.ReadFile("/proc/stat"); err == nil {
		next.cpuTotal, next.cpuIdle = parseStat(data)
		// /proc/stat counts in USER_HZ, 100 on every Linux architecture.
		h.CPU.BusySeconds = float64(next.cpuTotal-next.cpuIdle) / 100
		h.CPU.IdleSeconds = float64(next.cpuIdle) / 100
		if elapsed > 0 && next.cpuTotal > prev.cpuTotal {
			busy := float64(next.cpuTotal-prev.cpuTotal) - float64(next.cpuIdle-prev.cpuIdle)
			h.CPU.Util = max(0, busy/float64(next.cpuTotal-prev.cpuTotal))
		}
	} else {
		fail("cpu", err)
	}
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		h.Memory = parseMeminfo(data)
	} else {
		fail("memory", err)
	}
	if data, err := os.ReadFile("/proc/vmstat"); err == nil {
		h.OOMKills = parseVmstat(data, "oom_kill")
	}
	if data, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		for _, fs := range parseMountinfo(data) {
			var st unix.Statfs_t
			if unix.Statfs(fs.Mount, &st) != nil {
				continue
			}
			unit := uint64(st.Frsize)
			if unit == 0 {
				unit = uint64(st.Bsize)
			}
			fs.Total, fs.Available = st.Blocks*unit, st.Bavail*unit
			fs.Used = (st.Blocks - st.Bfree) * unit
			h.Filesystems = append(h.Filesystems, fs)
		}
	} else {
		fail("filesystems", err)
	}
	if data, err := os.ReadFile("/proc/net/dev"); err == nil {
		h.Interfaces = parseNetDev(data)
		next.interfaces = make(map[string][2]uint64, len(h.Interfaces))
		for i := range h.Interfaces {
			n := &h.Interfaces[i]
			next.interfaces[n.Name] = [2]uint64{n.RxBytes, n.TxBytes}
			if old, ok := prev.interfaces[n.Name]; ok && elapsed > 0 {
				n.RxRate, n.TxRate = rate(old[0], n.RxBytes, elapsed), rate(old[1], n.TxBytes, elapsed)
			}
		}
	} else {
		fail("network", err)
	}
	if data, err := os.ReadFile("/proc/diskstats"); err == nil {
		stats := parseDiskstats(data)
		next.disks = stats
		for _, name := range blockDevices() {
			cur, ok := stats[name]
			if !ok {
				continue
			}
			d := Disk{Name: name, ReadBytes: cur[0] * 512, WriteBytes: cur[1] * 512, BusySeconds: float64(cur[2]) / 1000}
			if label, err := os.ReadFile(filepath.Join("/sys/block", name, "dm/name")); err == nil {
				d.Label = strings.TrimSpace(string(label))
			}
			if old, ok := prev.disks[name]; ok && elapsed > 0 {
				d.ReadRate = rate(old[0], cur[0], elapsed) * 512
				d.WriteRate = rate(old[1], cur[1], elapsed) * 512
				d.Busy = min(1, rate(old[2], cur[2], elapsed)/1000)
			}
			h.Disks = append(h.Disks, d)
		}
	} else {
		fail("disks", err)
	}
	if data, err := os.ReadFile("/proc/mdstat"); err == nil {
		h.MD = parseMdstat(data)
	}
	return h, next
}

func rate(old, cur uint64, seconds float64) float64 {
	if cur < old {
		return 0 // counter reset
	}
	return float64(cur-old) / seconds
}

func osRelease() string {
	for _, path := range []string{"/etc/os-release", "/usr/lib/os-release"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			if value, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
				return strings.Trim(value, `"'`)
			}
		}
	}
	return runtime.GOOS
}

func cpuModel() string {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	for _, key := range []string{"model name", "Model", "Hardware"} {
		for _, line := range strings.Split(string(data), "\n") {
			name, value, ok := strings.Cut(line, ":")
			if ok && strings.TrimSpace(name) == key {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

// parseStat returns the cumulative CPU jiffies: all, and idle + iowait.
// guest time is already counted in user, so only the first 8 fields add up.
func parseStat(data []byte) (total, idle uint64) {
	line, _, _ := bytes.Cut(data, []byte("\n"))
	f := strings.Fields(string(line))
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0
	}
	for i := 1; i < len(f) && i <= 8; i++ {
		v, _ := strconv.ParseUint(f[i], 10, 64)
		total += v
		if i == 4 || i == 5 {
			idle += v
		}
	}
	return total, idle
}

func parseMeminfo(data []byte) Memory {
	var m Memory
	fields := map[string]*uint64{"MemTotal": &m.Total, "MemAvailable": &m.Available, "SwapTotal": &m.SwapTotal, "SwapFree": &m.SwapFree}
	for _, line := range strings.Split(string(data), "\n") {
		name, value, ok := strings.Cut(line, ":")
		if target := fields[name]; ok && target != nil {
			f := strings.Fields(value)
			if len(f) > 0 {
				v, _ := strconv.ParseUint(f[0], 10, 64)
				*target = v * 1024
			}
		}
	}
	return m
}

func parseVmstat(data []byte, key string) uint64 {
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, key+" "); ok {
			v, _ := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			return v
		}
	}
	return 0
}

// parseMountinfo lists disk filesystems, once per device, skipping bind
// mounts of subdirectories.
func parseMountinfo(data []byte) []Filesystem {
	var out []Filesystem
	seen := make(map[string]bool)
	for _, line := range strings.Split(string(data), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		f, g := strings.Fields(before), strings.Fields(after)
		if len(f) < 5 || len(g) < 2 || !diskFilesystems[g[0]] || f[3] != "/" || seen[f[2]] {
			continue
		}
		seen[f[2]] = true
		out = append(out, Filesystem{Mount: unescapeMount(f[4]), Type: g[0], Source: unescapeMount(g[1])})
		if len(out) == maxMounts {
			break
		}
	}
	return out
}

// unescapeMount decodes the octal escapes (\040 for a space) of mountinfo.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseNetDev(data []byte) []Interface {
	var out []Interface
	for _, line := range strings.Split(string(data), "\n") {
		name, values, ok := strings.Cut(line, ":")
		name = strings.TrimSpace(name)
		f := strings.Fields(values)
		if !ok || len(f) < 16 || name == "lo" || strings.HasPrefix(name, "veth") {
			continue
		}
		v := make([]uint64, 16)
		for i := range v {
			v[i], _ = strconv.ParseUint(f[i], 10, 64)
		}
		out = append(out, Interface{Name: name, RxBytes: v[0], RxErrors: v[2], RxDrops: v[3], TxBytes: v[8], TxErrors: v[10], TxDrops: v[11]})
		if len(out) == maxInterfaces {
			break
		}
	}
	return out
}

func parseDiskstats(data []byte) map[string][3]uint64 {
	out := make(map[string][3]uint64)
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 13 {
			continue
		}
		var v [3]uint64
		for i, field := range []int{5, 9, 12} {
			v[i], _ = strconv.ParseUint(f[field], 10, 64)
		}
		out[f[2]] = v
	}
	return out
}

// blockDevices lists whole disks (not partitions) from /sys/block.
func blockDevices() []string {
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		virtual := false
		for _, prefix := range virtualDisks {
			virtual = virtual || strings.HasPrefix(e.Name(), prefix)
		}
		if !virtual {
			out = append(out, e.Name())
		}
		if len(out) == maxDisks {
			break
		}
	}
	return out
}

// parseMdstat reads /proc/mdstat: a header line per array, then a line
// with the member counts and up/down map, then optionally a progress line.
func parseMdstat(data []byte) []MDArray {
	var out []MDArray
	var cur *MDArray
	for _, line := range strings.Split(string(data), "\n") {
		if name, rest, ok := strings.Cut(line, " : "); ok && strings.HasPrefix(name, "md") {
			f := strings.Fields(rest)
			a := MDArray{Name: name}
			if len(f) > 0 {
				a.State = f[0]
			}
			i := 1
			if i < len(f) && strings.HasPrefix(f[i], "(") { // (auto-read-only)
				a.State += " " + f[i]
				i++
			}
			if i < len(f) && strings.HasPrefix(f[i], "raid") || i < len(f) && f[i] == "linear" {
				a.Level = f[i]
			}
			out = append(out, a)
			cur = &out[len(out)-1]
			continue
		}
		if cur == nil {
			continue
		}
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			cur = nil
		case strings.Contains(trimmed, "blocks"):
			for _, f := range strings.Fields(trimmed) {
				if !strings.HasPrefix(f, "[") || !strings.HasSuffix(f, "]") {
					continue
				}
				if strings.Contains(f, "/") {
					cur.Devices = f
				} else {
					cur.Status = f
				}
			}
			cur.Degraded = strings.Contains(cur.Status, "_")
			if present, expected, ok := strings.Cut(strings.Trim(cur.Devices, "[]"), "/"); ok && present != expected {
				cur.Degraded = true
			}
		case strings.Contains(trimmed, "%"):
			// [==>.....]  recovery = 12.6% (...) finish=...
			if _, action, ok := strings.Cut(trimmed, "] "); ok {
				f := strings.Fields(action)
				if len(f) >= 3 && f[1] == "=" {
					cur.Action = f[0] + " " + f[2]
				}
			}
		}
	}
	return out
}

// readZFS asks zpool when the kernel module is loaded; without the command
// it still reports each pool's state from the module's kstats.
func readZFS(ctx context.Context) ([]ZPool, error) {
	states, err := filepath.Glob("/proc/spl/kstat/zfs/*/state")
	if err != nil || len(states) == 0 {
		return nil, nil
	}
	zpool := ""
	for _, path := range []string{"/usr/sbin/zpool", "/sbin/zpool", "/usr/local/sbin/zpool"} {
		if _, err := os.Stat(path); err == nil {
			zpool = path
			break
		}
	}
	if zpool == "" {
		zpool, _ = exec.LookPath("zpool")
	}
	if zpool == "" {
		var pools []ZPool
		for _, path := range states {
			state, _ := os.ReadFile(path)
			pools = append(pools, ZPool{Name: filepath.Base(filepath.Dir(path)), Health: strings.TrimSpace(string(state))})
		}
		return pools, errors.New("zpool command not found, health only")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	list, err := exec.CommandContext(ctx, zpool, "list", "-Hp", "-o", "name,size,alloc,free,frag,cap,health").Output()
	if err != nil {
		return nil, err
	}
	pools := parseZpoolList(list)
	status, err := exec.CommandContext(ctx, zpool, "status", "-p").Output()
	if err != nil {
		return pools, err
	}
	details := parseZpoolStatus(status)
	for i := range pools {
		if d, ok := details[pools[i].Name]; ok {
			pools[i].Status, pools[i].Scan, pools[i].Errors, pools[i].Devices = d.Status, d.Scan, d.Errors, d.Devices
		}
	}
	return pools, nil
}

func parseZpoolList(data []byte) []ZPool {
	var out []ZPool
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 7 {
			continue
		}
		p := ZPool{Name: f[0], Health: f[6]}
		p.Size, _ = strconv.ParseUint(f[1], 10, 64)
		p.Alloc, _ = strconv.ParseUint(f[2], 10, 64)
		p.Free, _ = strconv.ParseUint(f[3], 10, 64)
		p.Frag, _ = strconv.Atoi(f[4])
		p.Capacity, _ = strconv.Atoi(f[5])
		out = append(out, p)
	}
	return out
}

// parseZpoolStatus reads the text of `zpool status -p` (OpenZFS before
// 2.3 has no JSON output): per pool, its status note, scan and errors
// lines, and the device tree with error counts.
func parseZpoolStatus(data []byte) map[string]ZPool {
	out := make(map[string]ZPool)
	var cur *ZPool
	var key string
	inConfig := false
	flush := func() {
		if cur != nil {
			out[cur.Name] = *cur
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "pool: "); ok && !strings.HasPrefix(line, "\t") {
			flush()
			cur, key, inConfig = &ZPool{Name: name}, "", false
			continue
		}
		if cur == nil {
			continue
		}
		if inConfig {
			row, ok := strings.CutPrefix(line, "\t")
			if !ok || strings.TrimSpace(row) == "" {
				if strings.TrimSpace(line) == "" && len(cur.Devices) > 0 {
					inConfig = false
				}
				continue
			}
			f := strings.Fields(row)
			if f[0] == "NAME" {
				continue
			}
			d := ZDevice{Name: f[0], Depth: (len(row) - len(strings.TrimLeft(row, " "))) / 2}
			if len(f) > 1 {
				d.State = f[1]
			}
			if len(f) >= 5 {
				d.Read, _ = strconv.ParseUint(f[2], 10, 64)
				d.Write, _ = strconv.ParseUint(f[3], 10, 64)
				d.Cksum, _ = strconv.ParseUint(f[4], 10, 64)
				if len(f) > 5 {
					d.Note = strings.Join(f[5:], " ")
				}
			}
			cur.Devices = append(cur.Devices, d)
			continue
		}
		if strings.HasPrefix(line, "\t") && key != "" {
			// Continuation of a multi-line value; a running scrub or
			// resilver puts its progress here.
			switch key {
			case "status":
				cur.Status += " " + strings.TrimSpace(line)
			case "scan":
				cur.Scan += "; " + strings.TrimSpace(line)
			}
			continue
		}
		name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		key, value = name, strings.TrimSpace(value)
		switch name {
		case "status":
			cur.Status = value
		case "scan":
			cur.Scan = value
		case "errors":
			cur.Errors = value
		case "config":
			inConfig = true
		}
	}
	flush()
	return out
}
