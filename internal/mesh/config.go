package mesh

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"gomesh/internal/registry"

	"gopkg.in/yaml.v3"
)

type Config struct {
	// Node is this node's identity. Its alias and overlay address come from
	// the registry entry with this key's peer ID.
	Node struct {
		PrivateKey string `yaml:"private_key"`
	}
	Registry struct{ Source, Cache string }
	Control  struct {
		Socket string
		Group  string // owning group of the socket; default gomesh
	}
	Listeners []Listener
	Inbound   []Rule
	Services  []Service
	CLI       struct {
		Policy struct {
			AllowFwd string `yaml:"allow_fwd"`
		}
	}
	// Forwarding is the sending side's path search: how many relays a
	// forwarded path from this node may use. Relays and targets do not need
	// the same value; they only check protocolMaxRelays.
	Forwarding struct {
		MaxRelayHops int `yaml:"max_relay_hops"`
	}
	RelayService struct {
		Limits RelayLimits
	} `yaml:"relay_service"`
}

type RelayLimits struct {
	Bandwidth           string `json:"bandwidth"`
	PerSessionBandwidth string `yaml:"per_session_bandwidth" json:"per_session_bandwidth"`
	MaxSessions         int    `yaml:"max_sessions" json:"max_sessions"`
}

func bandwidth(value string) (float64, error) {
	if value == "" || value == "unlimited" {
		return 0, nil
	}
	for _, unit := range []struct {
		suffix     string
		multiplier float64
	}{
		{"Gbps", 1e9}, {"Mbps", 1e6}, {"Kbps", 1e3}, {"bps", 1},
	} {
		if number, ok := strings.CutSuffix(value, unit.suffix); ok {
			n, err := strconv.ParseFloat(number, 64)
			if err == nil && n >= 8/unit.multiplier && n <= 1e12/unit.multiplier {
				return n * unit.multiplier / 8, nil
			}
			break
		}
	}
	return 0, fmt.Errorf("invalid bandwidth %q", value)
}

// Service is a named entry point that inbound rules grant by name.
// Type subprocess runs Command per session. Type exit makes this node an
// exit: the session names a host and port, which this node dials from its
// own network, with no destination restriction (internal networks
// included), like a tailscale exit node.
type Service struct {
	Name, Type string
	Command    []string
	// type exit only: also reach this host itself (loopback, its own
	// addresses, link-local incl. cloud metadata) or the private networks
	// it sits on. See exitCheck.
	AllowLocal   bool `yaml:"allow_local"`
	AllowPrivate bool `yaml:"allow_private"`
}

func (c Config) service(name string) (Service, bool) {
	for _, s := range c.Services {
		if s.Name == name {
			return s, true
		}
	}
	return Service{}, false
}

type Rule struct {
	Name      string
	Proto     protocols
	Ports     []string
	Services  []string
	FromPeers []string `yaml:"from_peers"`
	FromTags  []string `yaml:"from_tags"`
	ranges    [][2]uint16
}

type protocols []string

func (p *protocols) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var value string
		if err := n.Decode(&value); err != nil {
			return err
		}
		*p = []string{value}
		return nil
	}
	var values []string
	if err := n.Decode(&values); err != nil {
		return err
	}
	*p = values
	return nil
}

// LoadConfig reads a local config. The config path and the file paths in
// it may start with ~/ (see homePath): a command line from BORG_RSH and
// the like reaches gomesh without a shell to expand it.
func LoadConfig(path string) (Config, error) {
	var config Config
	path, err := homePath(path)
	if err != nil {
		return config, err
	}
	f, err := os.Open(path)
	if err != nil {
		return config, err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(&config); err != nil {
		if strings.Contains(err.Error(), "field alias not found") {
			return config, fmt.Errorf("%s: node.alias is no longer used (the alias comes from the registry entry with this key's peer ID); remove it", path)
		}
		return config, err
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return config, errors.New("expected one local YAML document")
	}
	if err := config.expandPaths(); err != nil {
		return config, err
	}
	return config, config.validate()
}

// expandPaths applies homePath to the file paths of the config. A registry
// source that is a URL is left alone.
func (c *Config) expandPaths() error {
	paths := []*string{&c.Node.PrivateKey, &c.Registry.Cache, &c.Control.Socket}
	if !strings.Contains(c.Registry.Source, "://") {
		paths = append(paths, &c.Registry.Source)
	}
	for i := range c.Listeners {
		paths = append(paths, &c.Listeners[i].Auth.CredentialsFile)
	}
	for _, path := range paths {
		expanded, err := homePath(*path)
		if err != nil {
			return err
		}
		*path = expanded
	}
	return nil
}

// homePath replaces a leading "~/" (or a lone "~") in path with the home
// directory of the user running gomesh ($HOME). ~user is not supported.
func homePath(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		if strings.HasPrefix(path, "~") {
			return "", fmt.Errorf("path %q: only ~/ (this user's home) is supported", path)
		}
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("path %q: %w", path, err)
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
}

func (c *Config) validate() error {
	// control.socket is checked by ServeControl: a config used only with
	// dial/rsh --nodaemon needs none.
	if c.Node.PrivateKey == "" {
		return errors.New("node.private_key is required")
	}
	switch hops := &c.Forwarding.MaxRelayHops; {
	case *hops == 0:
		*hops = defaultMaxRelayHops
	case *hops < 1 || *hops > protocolMaxRelays:
		return fmt.Errorf("forwarding.max_relay_hops must be between 1 and %d", protocolMaxRelays)
	}
	limits := c.RelayService.Limits
	if limits.MaxSessions < 0 {
		return errors.New("relay max_sessions must be nonnegative")
	}
	if _, err := bandwidth(limits.Bandwidth); err != nil {
		return err
	}
	if _, err := bandwidth(limits.PerSessionBandwidth); err != nil {
		return err
	}
	if err := validateListeners(c.Listeners); err != nil {
		return err
	}
	services := make(map[string]bool)
	for _, s := range c.Services {
		valid := s.Type == "subprocess" && len(s.Command) > 0 && s.Command[0] != "" && !s.AllowLocal && !s.AllowPrivate ||
			s.Type == "exit" && len(s.Command) == 0
		if s.Name == "" || s.Name == statusService || s.Name == metricsService || services[s.Name] || !valid {
			return fmt.Errorf("invalid or duplicate service %q", s.Name)
		}
		services[s.Name] = true
	}
	for i := range c.Inbound {
		r := &c.Inbound[i]
		r.ranges = nil
		for _, proto := range r.Proto {
			if proto != "tcp" && proto != "udp" {
				return fmt.Errorf("invalid protocol in rule %q", r.Name)
			}
		}
		if len(r.Ports) > 0 && len(r.Proto) == 0 {
			return fmt.Errorf("rule %q lists ports but no proto", r.Name)
		}
		for _, port := range r.Ports {
			first, last, rangePort := strings.Cut(port, "-")
			if !rangePort {
				last = first
			}
			low, lowErr := strconv.ParseUint(first, 10, 16)
			high, highErr := strconv.ParseUint(last, 10, 16)
			if lowErr != nil || highErr != nil || low > high {
				return fmt.Errorf("invalid port %q in rule %q", port, r.Name)
			}
			r.ranges = append(r.ranges, [2]uint16{uint16(low), uint16(high)})
		}
	}
	return nil
}

// allows reports whether the inbound rules let alias open req. local marks
// a session to this node itself from a frontend whose clients are on this
// host (see frontend.local).
func (c Config) allows(alias string, node registry.Node, req request, local bool) bool {
	if local && req.Port != 0 && req.Service == "" {
		// A local client reaches this node's ports over localhost anyway.
		// Services still need a rule: they run commands as the daemon's user.
		return true
	}
	for _, r := range c.Inbound {
		if len(r.FromPeers) == 0 && len(r.FromTags) == 0 {
			continue
		}
		if len(r.FromPeers) > 0 && !slices.Contains(r.FromPeers, alias) {
			continue
		}
		if len(r.FromTags) > 0 && !slices.ContainsFunc(r.FromTags, func(tag string) bool { return slices.Contains(node.Tags, tag) }) {
			continue
		}
		if req.Service != "" && slices.Contains(r.Services, req.Service) {
			return true
		}
		proto := "tcp"
		if req.UDP {
			proto = "udp"
		}
		// An exit request carries a port too, but only a service rule grants it.
		if req.Service == "" && req.Port != 0 && slices.Contains(r.Proto, proto) &&
			slices.ContainsFunc(r.ranges, func(p [2]uint16) bool { return p[0] <= req.Port && req.Port <= p[1] }) {
			return true
		}
	}
	return false
}

func (c Config) allowsSession(alias string, node registry.Node, req request, local bool) bool {
	if req.UDP {
		// Each UDP datagram is authorized independently against the admitted policy.
		return true
	}
	if req.Service == "status" {
		for _, r := range c.Inbound {
			if slices.Contains(r.Services, "status") {
				return c.allows(alias, node, req, local)
			}
		}
		return true
	}
	return c.allows(alias, node, req, local)
}
