package registry

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"gopkg.in/yaml.v3"
)

type Node struct {
	PeerID    string     `yaml:"peer_id"`
	IPv6      netip.Addr `yaml:"ipv6"`
	Tags      []string
	Endpoints []string
	Relay     struct{ Enabled bool }
}

type rule struct {
	Name  string
	Match struct {
		LocalTags []string `yaml:"local_tags"`
		// Each entry is a CIDR or the name of an underlay.ip_sets entry.
		RemoteIPNotIn []string `yaml:"remote_ip_not_in"`
	}
	DenyTransports []string       `yaml:"deny_transports"`
	remoteIPNotIn  []netip.Prefix // RemoteIPNotIn with the sets expanded
}

type document struct {
	Version  int
	Revision uint64
	Network  struct {
		Name   string
		Prefix netip.Prefix `yaml:"ipv6_prefix"`
		Domain string
	}
	Nodes    map[string]Node
	Underlay struct {
		Defaults struct{ Transports []string }
		// IPSets names lists of CIDRs that rules can use in place of a
		// CIDR, e.g. an organization's address blocks.
		IPSets map[string][]netip.Prefix `yaml:"ip_sets"`
		Rules  []rule
	}
	RelayPolicy struct {
		Classes map[string]struct {
			AllowedTags []string `yaml:"allowed_tags"`
		}
	} `yaml:"relay_policy"`
}

// Registry is immutable after parsing. Accessors copy mutable fields.
type Registry struct {
	doc     document
	aliases map[peer.ID]string
	content []byte
}

var label = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func Parse(data []byte) (*Registry, error) {
	var doc document
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected one registry YAML document")
	}

	prefix := doc.Network.Prefix
	if doc.Version != 1 || doc.Network.Name == "" || !prefix.Addr().Is6() || prefix.Addr().Is4In6() || prefix != prefix.Masked() {
		return nil, errors.New("invalid registry version or network")
	}
	for _, part := range strings.Split(doc.Network.Domain, ".") {
		if !label.MatchString(part) {
			return nil, fmt.Errorf("invalid registry domain %q", doc.Network.Domain)
		}
	}
	// Aliases and peer IDs must map one-to-one. Alias uniqueness comes from
	// the decoder, which rejects duplicate mapping keys (TestParseRejectsDuplicateAlias);
	// peer ID and IPv6 uniqueness are checked below.
	aliases := make(map[peer.ID]string, len(doc.Nodes))
	addresses := make(map[netip.Addr]string, len(doc.Nodes))
	for alias, node := range doc.Nodes {
		if !label.MatchString(alias) {
			return nil, fmt.Errorf("invalid node alias %q", alias)
		}
		id, err := peer.Decode(node.PeerID)
		if err != nil {
			return nil, fmt.Errorf("node %q peer ID: %w", alias, err)
		}
		if previous, ok := aliases[id]; ok {
			return nil, fmt.Errorf("nodes %q and %q share a peer ID", previous, alias)
		}
		if node.IPv6.Is4In6() || !prefix.Contains(node.IPv6) {
			return nil, fmt.Errorf("node %q IPv6 must belong to %s", alias, prefix)
		}
		if node.IPv6 == prefix.Masked().Addr() {
			// <prefix>:: is every node's TUN interface address (the local
			// end of the overlay, never seen outside the host).
			return nil, fmt.Errorf("node %q IPv6 %s is reserved (the first address of %s, used by every TUN device)", alias, node.IPv6, prefix)
		}
		if previous, ok := addresses[node.IPv6]; ok {
			return nil, fmt.Errorf("nodes %q and %q share an IPv6 address", previous, alias)
		}
		for _, endpoint := range node.Endpoints {
			addr, err := ma.NewMultiaddr(endpoint)
			if err != nil || len(addr) == 0 {
				return nil, fmt.Errorf("node %q has invalid endpoint %q", alias, endpoint)
			}
			for _, component := range addr {
				if component.Protocol().Code == ma.P_CIRCUIT {
					return nil, fmt.Errorf("node %q has circuit endpoint %q", alias, endpoint)
				}
			}
			_, suffix := peer.SplitAddr(addr)
			if suffix != "" && suffix != id {
				return nil, fmt.Errorf("node %q endpoint names a different peer", alias)
			}
		}
		node.PeerID = id.String()
		doc.Nodes[alias] = node
		aliases[id] = alias
		addresses[node.IPv6] = alias
	}
	if err := validateTransports(doc.Underlay.Defaults.Transports); err != nil {
		return nil, err
	}
	for name, set := range doc.Underlay.IPSets {
		if !label.MatchString(name) || len(set) == 0 {
			return nil, fmt.Errorf("invalid underlay ip set %q", name)
		}
	}
	for i := range doc.Underlay.Rules {
		r := &doc.Underlay.Rules[i]
		if err := validateTransports(r.DenyTransports); err != nil {
			return nil, fmt.Errorf("underlay rule %q: %w", r.Name, err)
		}
		for _, entry := range r.Match.RemoteIPNotIn {
			if set, ok := doc.Underlay.IPSets[entry]; ok {
				r.remoteIPNotIn = append(r.remoteIPNotIn, set...)
				continue
			}
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("underlay rule %q: %q is neither a CIDR nor an ip set", r.Name, entry)
			}
			r.remoteIPNotIn = append(r.remoteIPNotIn, prefix)
		}
	}
	return &Registry{doc: doc, aliases: aliases, content: bytes.Clone(data)}, nil
}

// Content is the plaintext document this registry was parsed from.
func (r *Registry) Content() []byte { return bytes.Clone(r.content) }

func validateTransports(transports []string) error {
	for _, transport := range transports {
		if transport != "tcp" && transport != "quic" {
			return fmt.Errorf("unknown transport %q", transport)
		}
	}
	return nil
}

func (r *Registry) Revision() uint64 { return r.doc.Revision }

func (r *Registry) HasPeer(id peer.ID) bool {
	_, ok := r.aliases[id]
	return ok
}

func (r *Registry) Node(alias string) (Node, bool) {
	n, ok := r.doc.Nodes[alias]
	n.Tags = slices.Clone(n.Tags)
	n.Endpoints = slices.Clone(n.Endpoints)
	return n, ok
}

func (r *Registry) AllowsTransport(alias string, remote netip.Addr, transport string) bool {
	local, ok := r.doc.Nodes[alias]
	if !ok || !remote.IsValid() || (transport != "tcp" && transport != "quic") {
		return false
	}
	defaults := r.doc.Underlay.Defaults.Transports
	if defaults != nil && !slices.Contains(defaults, transport) {
		return false
	}
	for _, rule := range r.doc.Underlay.Rules {
		if !slices.Contains(rule.DenyTransports, transport) || !hasTags(local.Tags, rule.Match.LocalTags) {
			continue
		}
		if !slices.ContainsFunc(rule.remoteIPNotIn, func(p netip.Prefix) bool { return p.Contains(remote.Unmap()) }) {
			return false
		}
	}
	return true
}

func (r *Registry) AllowsRelay(class string, id peer.ID) bool {
	node := r.doc.Nodes[r.aliases[id]]
	policy, ok := r.doc.RelayPolicy.Classes[class]
	return ok && node.Relay.Enabled && hasTags(node.Tags, policy.AllowedTags)
}

func hasTags(tags, required []string) bool {
	for _, tag := range required {
		if !slices.Contains(tags, tag) {
			return false
		}
	}
	return true
}

func (r *Registry) Alias(id peer.ID) (string, bool) {
	alias, ok := r.aliases[id]
	return alias, ok
}

func (r *Registry) IsRelay(id peer.ID) bool {
	return r.doc.Nodes[r.aliases[id]].Relay.Enabled
}

func (r *Registry) Relays() []peer.ID {
	var ids []peer.ID
	for id := range r.aliases {
		if r.IsRelay(id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (r *Registry) Aliases() []string {
	names := make([]string, 0, len(r.doc.Nodes))
	for alias := range r.doc.Nodes {
		names = append(names, alias)
	}
	slices.Sort(names)
	return names
}

func (r *Registry) Domain() string { return r.doc.Network.Domain }

// Prefix is the overlay prefix; its first address (::) is every node's TUN address.
func (r *Registry) Prefix() netip.Prefix { return r.doc.Network.Prefix.Masked() }

func (r *Registry) Resolve(host string) (string, bool) {
	if addr, err := netip.ParseAddr(host); err == nil {
		for alias, node := range r.doc.Nodes {
			if node.IPv6 == addr {
				return alias, true
			}
		}
		return "", false
	}
	suffix := "." + r.Domain()
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if !strings.HasSuffix(host, suffix) {
		return "", false
	}
	alias := strings.TrimSuffix(host, suffix)
	_, found := r.doc.Nodes[alias]
	return alias, found
}
