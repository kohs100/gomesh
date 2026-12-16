package registry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gomesh/internal/identity"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestRevisionAndRevoke(t *testing.T) {
	dir := t.TempDir()
	local, err := identity.Generate(filepath.Join(dir, "local.key"))
	if err != nil {
		t.Fatal(err)
	}
	remote, err := identity.Generate(filepath.Join(dir, "remote.key"))
	if err != nil {
		t.Fatal(err)
	}

	source, cache := filepath.Join(dir, "registry.yaml"), filepath.Join(dir, "cache.yaml")
	write := func(revision int, includeRemote bool) {
		t.Helper()
		data := fmt.Sprintf(`version: 1
revision: %d
network: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}
nodes:
  local: {peer_id: %s, ipv6: 'fd00::10'}
`, revision, local)
		if includeRemote {
			data += fmt.Sprintf("  remote: {peer_id: %s, ipv6: 'fd00::2'}\n", remote)
		}
		if err := os.WriteFile(source, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	write(1, true)
	store, err := Open(ctx, source, cache, "local", local)
	if err != nil {
		t.Fatal(err)
	}
	if store.Status().LastSuccess.IsZero() {
		t.Fatal("initial fetch time missing")
	}

	var events []string
	session := Session{SourcePeer: local, TargetPeer: local, Path: []peer.ID{remote}, Close: func() error {
		events = append(events, "session")
		return nil
	}}
	release, err := store.Admit(session, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	write(1, false)
	if err := store.Refresh(ctx, nil); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict, got %v", err)
	}

	write(2, false)
	err = store.Refresh(ctx, func(id peer.ID) error {
		if id != remote || store.Snapshot().HasPeer(id) {
			return errors.New("revoked peer still present or incorrect")
		}
		events = append(events, "peer")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(events, ",") != "peer,session" {
		t.Fatalf("unexpected revoke order: %v", events)
	}
	if _, err := store.Admit(session, nil); err == nil {
		t.Fatal("admitted revoked relay on stale path")
	}

	write(1, true)
	restarted, err := Open(ctx, source, cache, "local", local)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Snapshot().Revision() != 2 || !restarted.Status().StartedFromCache {
		t.Fatal("restart accepted rollback instead of using cached revision")
	}
}
