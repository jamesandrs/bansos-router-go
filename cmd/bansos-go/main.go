// Command bansos-go is the Go port of bansos-router: a local daemon
// routing chat requests across free model providers.
//
// Port in progress — see PORTING.md. Until parity, the TypeScript
// implementation (jamesandrs/bansos-router) is the reference.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/jamesandrs/bansos-router-go/internal/config"
)

// version is stamped by GoReleaser via -ldflags.
var version = "dev"

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		usage()
		return
	}
	switch args[0] {
	case "--version", "-v", "version":
		fmt.Println(version)
	case "--help", "-h", "help":
		usage()
	case "config":
		// print the effective (normalized) config, for parity checks
		cfg, invalid := config.Load(config.ConfigFile())
		if invalid {
			fmt.Fprintf(os.Stderr, "%s is not a valid JSON object; using defaults\n", config.ConfigFile())
		}
		out, _ := json.MarshalIndent(cfg, "", "  ")
		fmt.Println(string(out))
	default:
		fmt.Fprintf(os.Stderr, "bansos-go: %q is not ported yet (see PORTING.md)\n", args[0])
		os.Exit(2)
	}
}

func usage() {
	fmt.Print(`bansos-go — free keyless coding models via a local router daemon

Usage:
  bansos-go --version   print version
  bansos-go config      print effective config (~/.bansos/config.json, normalized)

Daemon commands (start/stop/doctor/models/setup) land as the port
progresses; see PORTING.md. Until parity, use the TypeScript release:
https://github.com/jamesandrs/bansos-router
`)
}
