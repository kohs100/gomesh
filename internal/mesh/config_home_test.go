package mesh

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(t.TempDir(), "config.yaml")
	config := `node: {private_key: ~/.config/gomesh/identity.key}
registry: {source: ~/registry.yaml, cache: ~/.cache/gomesh/registry.cache.yaml}
control: {socket: /run/gomesh.sock}
listeners:
  - {name: s, type: socks5, listen: '0.0.0.0:1080', auth: {type: userpass, credentials_file: ~/users}}
`
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	for got, want := range map[string]string{
		c.Node.PrivateKey:                   filepath.Join(home, ".config/gomesh/identity.key"),
		c.Registry.Source:                   filepath.Join(home, "registry.yaml"),
		c.Registry.Cache:                    filepath.Join(home, ".cache/gomesh/registry.cache.yaml"),
		c.Control.Socket:                    "/run/gomesh.sock",
		c.Listeners[0].Auth.CredentialsFile: filepath.Join(home, "users"),
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if err := os.WriteFile(path, []byte("node: {private_key: ~other/key}\nregistry: {source: https://example.com/r.yaml, cache: c}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("accepted ~user")
	}
}

func TestLoadConfigPathFromHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	config := "node: {private_key: k}\nregistry: {source: https://example.com/r.yaml, cache: c}\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig("~/config.yaml"); err != nil {
		t.Fatal(err)
	}
}

// node.alias is gone: the alias comes from the registry entry for the
// key's peer ID. A config that still sets it is rejected, not ignored.
func TestConfigRejectsAlias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("node: {alias: a, private_key: k}\nregistry: {source: https://example.com/r.yaml, cache: c}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "node.alias is no longer used") {
		t.Fatalf("node.alias: %v", err)
	}
}
