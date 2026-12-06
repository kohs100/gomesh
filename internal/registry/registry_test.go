package registry

import (
	"fmt"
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
		"block": fmt.Sprintf("  a:\n    peer_id: %s\n    ipv6: 'fd00::1'\n  a:\n    peer_id: %s\n    ipv6: 'fd00::2'\n", first, second),
		"flow":  fmt.Sprintf("  a: {peer_id: %s, ipv6: 'fd00::1'}\n  a: {peer_id: %s, ipv6: 'fd00::2'}\n", first, second),
	} {
		data := "version: 1\nrevision: 1\nnetwork: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n" + nodes
		_, err := Parse([]byte(data))
		if err == nil || !strings.Contains(err.Error(), `"a"`) {
			t.Errorf("%s: duplicate alias accepted or unclear error: %v", name, err)
		}
	}
}
