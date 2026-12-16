package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"gomesh/internal/identity"
	"gomesh/internal/mesh"
	"gomesh/internal/registry"
)

const defaultSocket = "/var/lib/gomesh/control.sock"

func run(ctx context.Context, args []string) error {
	socket := os.Getenv("GOMESH_CONTROL_SOCKET")
	if socket == "" {
		socket = defaultSocket
	}
	if len(args) == 0 {
		return usage()
	}
	switch args[0] {
	case "keygen":
		if len(args) != 2 {
			return usage()
		}
		id, err := identity.Generate(args[1])
		if err != nil {
			return err
		}
		fmt.Println(id)
		return nil
	case "seal-registry":
		if len(args) != 3 {
			return usage()
		}
		return sealRegistry(args[1], args[2])
	case "serve":
		if len(args) != 2 {
			return usage()
		}
		return serve(ctx, args[1])
	case "status", "metrics":
		if len(args) > 2 {
			return usage()
		}
		alias := ""
		if len(args) == 2 {
			alias = args[1]
		}
		return mesh.ReadStatus(ctx, socket, alias, alias == "--all", args[0] == "metrics", os.Stdout)
	case "registry":
		if len(args) > 2 || len(args) == 2 && args[1] != "--json" {
			return usage()
		}
		return mesh.ReadRegistry(ctx, socket, len(args) == 2, os.Stdout)
	case "dial":
		config, rest, err := nodaemonArg(args[1:])
		if err != nil || len(rest) != 2 {
			return usage()
		}
		return dial(ctx, socket, config, rest[0], rest[1])
	case "rsh":
		config, alias, service, err := rshArgs(args[1:])
		if err != nil {
			return err
		}
		return dial(ctx, socket, config, alias, service)
	default:
		return usage()
	}
}

func usage() error {
	return errors.New("usage: gomesh keygen <key-file> | seal-registry <registry.yaml> <out> | serve <config.yaml> | status [<alias>|--all] | metrics [<alias>|--all] | registry [--json] | dial [--nodaemon <config.yaml>] <peer> <service> | rsh [--nodaemon <config.yaml>] --service <service> <host>")
}

// sealRegistry writes the registry encrypted to every node it lists; the
// output may be published anywhere, and only those nodes can read it.
func sealRegistry(in, out string) error {
	data, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	sealed, err := registry.Seal(data)
	if err != nil {
		return err
	}
	return os.WriteFile(out, sealed, 0o644)
}

// dial connects stdin/stdout to a service: through the daemon's control
// socket, or with --nodaemon through a node started in this process.
func dial(ctx context.Context, socket, config, alias, service string) error {
	if config == "" {
		return mesh.DialService(ctx, socket, alias, service, os.Stdin, os.Stdout)
	}
	cfg, err := mesh.LoadConfig(config)
	if err != nil {
		return err
	}
	return mesh.DialServiceNoDaemon(ctx, cfg, alias, service, os.Stdin, os.Stdout)
}

// nodaemonArg takes a leading --nodaemon <config> (or --nodaemon=<config>).
func nodaemonArg(args []string) (config string, rest []string, err error) {
	switch {
	case len(args) > 0 && args[0] == "--nodaemon":
		if len(args) < 2 || args[1] == "" {
			return "", nil, usage()
		}
		return args[1], args[2:], nil
	case len(args) > 0 && strings.HasPrefix(args[0], "--nodaemon="):
		config = strings.TrimPrefix(args[0], "--nodaemon=")
		if config == "" {
			return "", nil, usage()
		}
		return config, args[1:], nil
	}
	return "", args, nil
}

func rshArgs(args []string) (config, alias, service string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--service" || arg == "--nodaemon":
			i++
			if i == len(args) || args[i] == "" {
				return "", "", "", usage()
			}
			if arg == "--service" {
				service = args[i]
			} else {
				config = args[i]
			}
		case strings.HasPrefix(arg, "--service="):
			service = strings.TrimPrefix(arg, "--service=")
		case strings.HasPrefix(arg, "--nodaemon="):
			if config = strings.TrimPrefix(arg, "--nodaemon="); config == "" {
				return "", "", "", usage()
			}
		case arg == "--":
			i++
			if i == len(args) {
				return "", "", "", usage()
			}
			arg = args[i]
			fallthrough
		case !strings.HasPrefix(arg, "-"):
			_, host, found := strings.Cut(arg, "@")
			if found {
				arg = host
			}
			if arg == "" || service == "" {
				return "", "", "", usage()
			}
			return config, arg, service, nil
		case len(arg) == 2 && strings.ContainsRune("BbcDEeFIiJLlmOoPpQRSWw", rune(arg[1])):
			i++
		}
	}
	return "", "", "", usage()
}

func serve(ctx context.Context, path string) error {
	cfg, err := mesh.LoadConfig(path)
	if err != nil {
		return err
	}
	node, err := mesh.Start(ctx, cfg)
	if err != nil {
		return err
	}
	defer node.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	defer signal.Stop(reload)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-reload:
			case <-ticker.C:
			}
			if err := node.Refresh(ctx); err != nil && ctx.Err() == nil {
				log.Printf("registry refresh: %v", err)
			}
		}
	}()
	results := make(chan error, 2)
	go func() { results <- node.ServeControl(ctx) }()
	go func() { results <- node.ServeListeners(ctx) }()
	err = <-results
	cancel()
	return errors.Join(err, <-results)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code := 1
		var dial *mesh.DialError
		if errors.As(err, &dial) {
			switch dial.Code {
			case "PATH_FAILED":
				code = 2
			case "DENIED":
				code = 3
			case "NO_SUCH_SERVICE", "CONNECT_REFUSED":
				code = 4
			case "RESET":
				code = 5
			}
		}
		os.Exit(code)
	}
}
