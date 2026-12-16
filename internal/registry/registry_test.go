package registry

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"gomesh/internal/identity"
)

func TestParseRejectsDuplicateAlias(t *testing.T) {
	dir := t.TempDir()
	first, err := identity.Generate(filepath.Join(dir, "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := identity.Generate(filepath.Join(dir, "b.key"))
	if err != nil {
		t.Fatal(err)
	}
	for name, nodes := range map[string]string{
		"block": fmt.Sprintf("  a:\n    peer_id: %s\n    ipv6: 'fd00::10'\n  a:\n    peer_id: %s\n    ipv6: 'fd00::2'\n", first, second),
		"flow":  fmt.Sprintf("  a: {peer_id: %s, ipv6: 'fd00::10'}\n  a: {peer_id: %s, ipv6: 'fd00::2'}\n", first, second),
	} {
		data := "version: 1\nrevision: 1\nnetwork: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n" + nodes
		_, err := Parse([]byte(data))
		if err == nil || !strings.Contains(err.Error(), `"a"`) {
			t.Errorf("%s: duplicate alias accepted or unclear error: %v", name, err)
		}
	}
}

func TestParseRejectsReservedAddresses(t *testing.T) {
	id, err := identity.Generate(filepath.Join(t.TempDir(), "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"fd00::"} {
		data := fmt.Sprintf("version: 1\nrevision: 1\nnetwork: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n  a: {peer_id: %s, ipv6: '%s'}\n", id, addr)
		if _, err := Parse([]byte(data)); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("%s: reserved address accepted or unclear error: %v", addr, err)
		}
	}
	data := fmt.Sprintf("version: 1\nrevision: 1\nnetwork: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n  a: {peer_id: %s, ipv6: 'fd00::1'}\n", id)
	if _, err := Parse([]byte(data)); err != nil {
		t.Errorf("fd00::1 is a usable node address: %v", err)
	}
}

// Underlay rules can name ip_sets in place of CIDRs, mixed with CIDRs.
func TestUnderlayIPSets(t *testing.T) {
	id, err := identity.Generate(filepath.Join(t.TempDir(), "a.key"))
	if err != nil {
		t.Fatal(err)
	}
	head := fmt.Sprintf("version: 1\nrevision: 1\nnetwork: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n  a: {peer_id: %s, ipv6: 'fd00::10', tags: [campus]}\n", id)
	data := head + `underlay:
  ip_sets:
    campus-a: ['143.248.0.0/16', '137.68.0.0/18']
    lan: ['10.0.0.0/8', '192.168.0.0/16', 'fc00::/7']
  rules:
    - name: boundary
      match: {local_tags: [campus], remote_ip_not_in: [campus-a, lan, '110.76.64.0/18']}
      deny_transports: [quic]
`
	r, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	for addr, quic := range map[string]bool{
		"143.248.41.78": true, "137.68.1.1": true, "110.76.65.1": true,
		"192.168.1.200": true, "10.0.0.39": true, "fd81::1": true,
		"144.24.83.188": false, "2603:c024::1": false,
	} {
		if got := r.AllowsTransport("a", netip.MustParseAddr(addr), "quic"); got != quic {
			t.Errorf("quic to %s: %v, want %v", addr, got, quic)
		}
		if !r.AllowsTransport("a", netip.MustParseAddr(addr), "tcp") {
			t.Errorf("tcp to %s refused", addr)
		}
	}
	for name, bad := range map[string]string{
		"undefined set": `underlay:
  rules:
    - {name: x, match: {remote_ip_not_in: [nope]}, deny_transports: [quic]}
`,
		"bad set name": `underlay:
  ip_sets: {Bad_Name: ['10.0.0.0/8']}
`,
		"empty set": `underlay:
  ip_sets: {empty: []}
`,
		"bad cidr in set": `underlay:
  ip_sets: {x: ['10.0.0.0']}
`,
	} {
		if _, err := Parse([]byte(head + bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
