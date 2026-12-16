package registry

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"gomesh/internal/identity"

	"github.com/libp2p/go-libp2p/core/peer"
)

// A sealed registry opens with the key of any node in it, not with the key
// of a node left out, and the store caches the plaintext.
func TestSealedRegistry(t *testing.T) {
	dir := t.TempDir()
	key := func(name string) string { return filepath.Join(dir, name+".key") }
	var ids []peer.ID
	for _, name := range []string{"a", "b", "outsider"} {
		id, err := identity.Generate(key(name))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	plain := []byte(fmt.Sprintf("version: 1\nrevision: 3\nnetwork: {name: test, ipv6_prefix: 'fd00::/64', domain: mesh}\nnodes:\n  a: {peer_id: %s, ipv6: 'fd00::10', endpoints: [/ip4/192.0.2.7/tcp/4001]}\n  b: {peer_id: %s, ipv6: 'fd00::11'}\n", ids[0], ids[1]))
	sealed, err := Seal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if !isSealed(sealed) || bytes.Contains(sealed, []byte("192.0.2.7")) || bytes.Contains(sealed, []byte(ids[0].String())) {
		t.Fatal("sealed registry is not opaque")
	}
	source := filepath.Join(dir, "registry.age")
	if err := os.WriteFile(source, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i, name := range []string{"a", "b"} {
		k, err := identity.Load(key(name))
		if err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(dir, name+".cache")
		store, err := Open(ctx, source, cache, ids[i], WithIdentity(k))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if store.Snapshot().Revision() != 3 {
			t.Fatalf("%s: revision %d", name, store.Snapshot().Revision())
		}
		cached, err := os.ReadFile(cache)
		if err != nil || !bytes.Equal(cached, plain) {
			t.Fatalf("%s: cache is not the plaintext registry: %v", name, err)
		}
	}
	outsider, err := identity.Load(key("outsider"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, source, filepath.Join(dir, "o.cache"), ids[2], WithIdentity(outsider)); err == nil {
		t.Fatal("a node left out of the registry opened it")
	}
	if _, err := Open(ctx, source, filepath.Join(dir, "n.cache"), ids[0]); err == nil {
		t.Fatal("opened a sealed registry without an identity key")
	}
}
