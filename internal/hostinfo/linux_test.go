//go:build linux

package hostinfo

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const zpoolStatus = `  pool: data
 state: ONLINE
status: Some supported and requested features are not enabled on the pool.
	The pool can still be used, but some features are unavailable.
action: Enable all features using 'zpool upgrade'. Once this is done,
	the pool may no longer be accessible by software that does not support
	the features. See zpool-features(7) for details.
  scan: scrub repaired 0B in 07:44:07 with 0 errors on Tue Dec  1 08:00:38 2026
config:

	NAME                                     STATE     READ WRITE CKSUM
	data                                     ONLINE       0     0     0
	  raidz1-0                               ONLINE       0     0     0
	    scsi-SATA_HGST_HUS728T8TAL_VYGTD81M  ONLINE       0     0     0
	    scsi-SATA_HGST_HUS728T8TAL_VYH38BVR  ONLINE       0     0     0

errors: No known data errors

  pool: repodata
 state: DEGRADED
status: One or more devices could not be used because the label is missing or
	invalid.  Sufficient replicas exist for the pool to continue
	functioning in a degraded state.
action: Replace the device using 'zpool replace'.
   see: https://openzfs.github.io/openzfs-docs/msg/ZFS-8000-4J
  scan: resilver in progress since Wed Dec 16 01:00:00 2026
	1.20T / 6.25T scanned at 300M/s, 600G / 6.25T issued at 150M/s
	120G resilvered, 9.38% done, 10:58:12 to go
config:

	NAME                                    STATE     READ WRITE CKSUM
	repodata                                DEGRADED     0     0     0
	  mirror-0                              DEGRADED     0     0     0
	    scsi-SATA_ST8000DM004-2U91_WSC2PTM3  ONLINE       0     0     0
	    7413217383127139401                 UNAVAIL      0     0     0  was /dev/disk/by-id/old
	    scsi-SATA_ST8000DM004-2U91_WSC2NEW1  ONLINE       0     0    12  (resilvering)
	cache
	  nvme0n1p4                             ONLINE       0     0     0

errors: 2 data errors, use '-v' for a list
`

func TestParseZpoolStatus(t *testing.T) {
	pools := parseZpoolStatus([]byte(zpoolStatus))
	data, repo := pools["data"], pools["repodata"]
	if len(pools) != 2 || data.Errors != "No known data errors" || len(data.Devices) != 4 {
		t.Fatalf("data pool: %+v", data)
	}
	if !strings.HasPrefix(data.Status, "Some supported") || !strings.HasSuffix(data.Status, "unavailable.") {
		t.Fatalf("status note not joined: %q", data.Status)
	}
	if data.Devices[0].Depth != 0 || data.Devices[1].Depth != 1 || data.Devices[2].Depth != 2 {
		t.Fatalf("depths: %+v", data.Devices)
	}
	if !strings.Contains(repo.Scan, "resilver in progress") || !strings.Contains(repo.Scan, "9.38% done") {
		t.Fatalf("scan progress: %q", repo.Scan)
	}
	if repo.Errors != "2 data errors, use '-v' for a list" {
		t.Fatalf("errors: %q", repo.Errors)
	}
	byName := make(map[string]ZDevice)
	for _, d := range repo.Devices {
		byName[d.Name] = d
	}
	if d := byName["7413217383127139401"]; d.State != "UNAVAIL" || d.Note != "was /dev/disk/by-id/old" {
		t.Fatalf("missing device: %+v", d)
	}
	if d := byName["scsi-SATA_ST8000DM004-2U91_WSC2NEW1"]; d.Cksum != 12 || d.Note != "(resilvering)" {
		t.Fatalf("resilvering device: %+v", d)
	}
	if d := byName["cache"]; d.State != "" || d.Depth != 0 {
		t.Fatalf("cache section row: %+v", d)
	}
}

func TestParseZpoolList(t *testing.T) {
	pools := parseZpoolList([]byte("data\t64012192579584\t39452764717056\t24559427862528\t1\t61\tONLINE\n"))
	if len(pools) != 1 || pools[0].Size != 64012192579584 || pools[0].Capacity != 61 || pools[0].Health != "ONLINE" {
		t.Fatalf("%+v", pools)
	}
}

func TestParseMdstat(t *testing.T) {
	arrays := parseMdstat([]byte(`Personalities : [raid1]
md124 : active raid1 sdy3[1] sdz3[0]
      614336 blocks super 1.0 [2/2] [UU]
      bitmap: 0/1 pages [0KB], 65536KB chunk

md127 : active raid1 sdy1[1]
      228440064 blocks super 1.2 [2/1] [U_]
      [==>..................]  recovery = 12.6% (28819392/228440064) finish=17.2min speed=193406K/sec

md1 : inactive sdb[0](S)
      1046528 blocks super 1.2

unused devices: <none>
`))
	if len(arrays) != 3 {
		t.Fatalf("%+v", arrays)
	}
	if a := arrays[0]; a.Name != "md124" || a.Level != "raid1" || a.Devices != "[2/2]" || a.Status != "[UU]" || a.Degraded {
		t.Fatalf("healthy array: %+v", a)
	}
	if a := arrays[1]; !a.Degraded || a.Action != "recovery 12.6%" {
		t.Fatalf("degraded array: %+v", a)
	}
	if a := arrays[2]; a.State != "inactive" || a.Level != "" {
		t.Fatalf("inactive array: %+v", a)
	}
}

func TestParseMountinfo(t *testing.T) {
	fs := parseMountinfo([]byte(`22 1 253:0 / / rw,relatime shared:1 - xfs /dev/mapper/rl-root rw
23 22 0:21 / /proc rw - proc proc rw
40 22 253:0 /srv/x /mnt/bind rw - xfs /dev/mapper/rl-root rw
41 22 0:50 / /repodata/my\040data rw - zfs repodata/data rw
42 22 0:50 / /again rw - zfs repodata/data rw
`))
	if len(fs) != 2 || fs[0].Mount != "/" || fs[1].Mount != "/repodata/my data" || fs[1].Source != "repodata/data" {
		t.Fatalf("%+v", fs)
	}
}

func TestParseCounters(t *testing.T) {
	total, idle := parseStat([]byte("cpu  100 0 50 800 50 0 0 0 30 0\ncpu0 1 2 3\n"))
	if total != 1000 || idle != 850 {
		t.Fatalf("stat: %d %d", total, idle)
	}
	ifs := parseNetDev([]byte(`Inter-|   Receive
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 10 1 0 0 0 0 0 0 10 1 0 0 0 0 0 0
  eth0: 1000 10 1 2 0 0 0 0 2000 20 3 4 0 0 0 0
veth12: 5 1 0 0 0 0 0 0 5 1 0 0 0 0 0 0
`))
	if len(ifs) != 1 || ifs[0].RxBytes != 1000 || ifs[0].TxBytes != 2000 || ifs[0].RxDrops != 2 || ifs[0].TxErrors != 3 {
		t.Fatalf("net: %+v", ifs)
	}
	disks := parseDiskstats([]byte("   8       0 sda 100 0 2048 10 50 0 4096 20 0 300 30 0 0 0 0\n"))
	if disks["sda"] != [3]uint64{2048, 4096, 300} {
		t.Fatalf("disks: %v", disks)
	}
	m := parseMeminfo([]byte("MemTotal:       1000 kB\nMemFree: 5 kB\nMemAvailable:    400 kB\nSwapTotal: 0 kB\n"))
	if m.Total != 1000*1024 || m.Available != 400*1024 {
		t.Fatalf("mem: %+v", m)
	}
}

// TestSamplerOnThisHost runs two samples on the machine running the test:
// the second has rates, and nothing fails to read.
func TestSamplerOnThisHost(t *testing.T) {
	var s Sampler
	s.sample(context.Background())
	s.prev.at = s.prev.at.Add(-time.Second)
	s.sample(context.Background())
	h := s.Snapshot()
	if testing.Verbose() {
		out, _ := json.MarshalIndent(h, "", " ")
		t.Logf("%s", out)
	}
	if h.Hostname == "" || h.Kernel == "" || h.Memory.Total == 0 || h.CPU.Count == 0 || len(h.Filesystems) == 0 {
		t.Fatalf("%+v", h)
	}
	for _, e := range h.Errors {
		if !strings.HasPrefix(e, "zfs:") {
			t.Errorf("collect error: %s", e)
		}
	}
}
