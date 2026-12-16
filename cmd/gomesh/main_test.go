package main

import (
	"slices"
	"testing"
)

func TestRshArgs(t *testing.T) {
	for _, c := range []struct {
		args                   []string
		config, alias, service string
	}{
		{[]string{"--service", "borg", "home-01", "borg", "serve"}, "", "home-01", "borg"},
		{[]string{"--nodaemon", "c.yaml", "--service", "borg", "-p", "22", "user@home-01", "borg"}, "c.yaml", "home-01", "borg"},
		{[]string{"--service=borg", "--nodaemon=c.yaml", "--", "home-01"}, "c.yaml", "home-01", "borg"},
	} {
		config, alias, service, err := rshArgs(c.args)
		if err != nil || config != c.config || alias != c.alias || service != c.service {
			t.Errorf("rshArgs(%q) = %q %q %q %v", c.args, config, alias, service, err)
		}
	}
	for _, bad := range [][]string{{"--nodaemon"}, {"--nodaemon=", "--service", "x", "h"}, {"--nodaemon", "c.yaml", "h"}} {
		if _, _, _, err := rshArgs(bad); err == nil {
			t.Errorf("rshArgs(%q) accepted", bad)
		}
	}
}

func TestNodaemonArg(t *testing.T) {
	for _, c := range []struct {
		args   []string
		config string
		rest   []string
	}{
		{[]string{"b", "echo"}, "", []string{"b", "echo"}},
		{[]string{"--nodaemon", "c.yaml", "b", "echo"}, "c.yaml", []string{"b", "echo"}},
		{[]string{"--nodaemon=c.yaml", "b", "echo"}, "c.yaml", []string{"b", "echo"}},
	} {
		config, rest, err := nodaemonArg(c.args)
		if err != nil || config != c.config || !slices.Equal(rest, c.rest) {
			t.Errorf("nodaemonArg(%q) = %q %q %v", c.args, config, rest, err)
		}
	}
	for _, bad := range [][]string{{"--nodaemon"}, {"--nodaemon="}, {"--nodaemon", ""}} {
		if _, _, err := nodaemonArg(bad); err == nil {
			t.Errorf("nodaemonArg(%q) accepted", bad)
		}
	}
}
