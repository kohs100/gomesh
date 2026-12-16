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
	store, err := Open(ctx, source, cache, local)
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
	if st := store.Status(); !strings.Contains(st.LastError, "conflict") || st.LastAttempt.Before(st.LastSuccess) {
		t.Fatalf("failed fetch not recorded: %+v", st)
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
	if st := store.Status(); st.LastError != "" || !strings.Contains(string(store.Snapshot().Content()), "revision: 2") {
		t.Fatalf("accepted revision: %+v", st)
	}
	if _, err := store.Admit(session, nil); err == nil {
		t.Fatal("admitted revoked relay on stale path")
	}

	write(1, true)
	restarted, err := Open(ctx, source, cache, local)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Snapshot().Revision() != 2 || !restarted.Status().StartedFromCache {
		t.Fatal("restart accepted rollback instead of using cached revision")
	}
}

// A node finds itself by peer ID: a rename in the registry is followed, an
// address change is refused until restart, and a registry without this
// peer ID is not accepted.
func TestSelfByPeerID(t *testing.T) {
	dir := t.TempDir()
	local, err := identity.Generate(filepath.Join(dir, "local.key"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := identity.Generate(filepath.Join(dir, "other.key"))
	if err != nil {
		t.Fatal(err)
	}
	source, cache := filepath.Join(dir, "registry.yaml"), filepath.Join(dir, "cache.yaml")
	write := func(revision int, alias, ipv6 string) {
		t.Helper()
		data := fmt.Sprintf("version: 1\nrevision: %d\nnetwork: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n  %s: {peer_id: %s, ipv6: '%s'}\n", revision, alias, local, ipv6)
		if err := os.WriteFile(source, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	write(1, "before", "fd00::10")
	store, err := Open(ctx, source, cache, local)
	if err != nil {
		t.Fatal(err)
	}
	if alias, node := store.Self(); alias != "before" || node.IPv6.String() != "fd00::10" {
		t.Fatalf("Self() = %q %+v", alias, node)
	}
	write(2, "after", "fd00::10")
	if err := store.Refresh(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if alias, _ := store.Self(); alias != "after" {
		t.Fatalf("rename not followed: %q", alias)
	}
	write(3, "after", "fd00::11")
	if err := store.Refresh(ctx, nil); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("address change: %v", err)
	}
	if _, err := Open(ctx, source, filepath.Join(dir, "other.cache"), other); err == nil || !strings.Contains(err.Error(), "not in the registry") {
		t.Fatalf("unregistered peer ID: %v", err)
	}
}
