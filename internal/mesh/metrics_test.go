package mesh

import (
	"strings"
	"testing"

	"gomesh/internal/registry"
)

// TestMetricsNeedsARule: status is open to every member unless a rule
// lists it; metrics only to those a rule lists it for.
func TestMetricsNeedsARule(t *testing.T) {
	node := registry.Node{Tags: []string{"owned"}}
	open := Config{Inbound: []Rule{{Services: []string{"echo"}, FromTags: []string{"owned"}}}}
	if !open.allowsSession("x", node, request{Service: statusService}, false) {
		t.Fatal("status denied without a status rule")
	}
	if open.allowsSession("x", node, request{Service: metricsService}, false) {
		t.Fatal("metrics allowed without a rule listing it")
	}
	listed := Config{Inbound: []Rule{{Services: []string{metricsService}, FromTags: []string{"owned"}}}}
	if !listed.allowsSession("x", node, request{Service: metricsService}, false) {
		t.Fatal("metrics denied to a tag the rule lists")
	}
	if listed.allowsSession("x", registry.Node{}, request{Service: metricsService}, false) {
		t.Fatal("metrics allowed to a node without the tag")
	}
	for _, name := range []string{statusService, metricsService} {
		c := Config{Services: []Service{{Name: name, Type: "exit"}}}
		c.Node.PrivateKey = "key"
		if err := c.validate(); err == nil || !strings.Contains(err.Error(), "invalid or duplicate service") {
			t.Fatalf("a configured service may be named %q: %v", name, err)
		}
	}
}
