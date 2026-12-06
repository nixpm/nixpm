package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
)

const Version = "0.1.0"

func Run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 0
	}

	cmd := args[0]
	rest := args[1:]

	var err error
	switch cmd {
	case "-h", "--help", "help":
		printUsage()
		return 0
	case "-v", "--version", "version":
		fmt.Printf("nixpm %s (Universal Nix Package Manager — ABI nixpm.pkg/v1)\n", Version)
		return 0
	case "init":
		err = cmdInit(rest)
	case "install", "sync", "i":
		err = cmdInstall(rest)
	case "update", "up":
		err = cmdUpdate(rest)
	case "lock":
		err = cmdLock(rest)
	case "add":
		err = cmdAdd(rest)
	case "remove", "rm":
		err = cmdRemove(rest)
	case "build":
		err = cmdBuild(rest)
	case "run":
		err = cmdRun(rest)
	case "env":
		err = cmdEnv(rest)
	case "exec":
		err = cmdExec(rest)
	case "search":
		err = cmdSearch(rest)
	case "info":
		err = cmdInfo(rest)
	case "graph":
		err = cmdGraph(rest)
	case "cache":
		err = cmdCache(rest)
	case "registry":
		err = cmdRegistry(rest)
	case "apps":
		err = cmdApps(rest)
	case "affected":
		err = cmdAffected(rest)
	case "test":
		err = cmdTest(rest)
	case "task":
		err = cmdTask(rest)
	case "check":
		err = cmdCheck(rest)
	case "package":
		err = cmdPackage(rest)
	case "override":
		err = cmdOverride(rest)
	case "publish":
		err = cmdPublish(rest)
	case "ingest":
		err = cmdIngest(rest)
	case "doctor":
		err = cmdDoctor(rest)
	case "go-vendor":
		err = cmdGoVendor(rest)
	case "go-test":
		err = cmdGoTest(rest)
	case "go-compile":
		err = cmdGoCompile(rest)
	case "go-closures":
		err = cmdGoClosures(rest)
	default:
		fmt.Fprintf(os.Stderr, "nixpm: unknown command %q\n\n", cmd)
		printUsage()
		return 1
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func printUsage() {
	fmt.Print(`nixpm — Universal Nix-backed Package Manager (JS, Go, Rust)

Zero npm. Zero Cargo. Zero GOPROXY.
All packages are pre-compiled Nix derivations fetched from a shared binary cache
and assembled locally via minimal zero-copy compiler shims.

USAGE:
  nixpm <command> [flags]

PROJECT COMMANDS:
  init       Scaffold a new nixpm.toml manifest
  install    Resolve deps from registry, fetch from binary cache, assemble shims (--app, --affected)
  update     Re-resolve against the latest registry snapshot and show package diffs
  lock       Pin or sync nixpm.lock with flake.lock (--sync-flake, --check-flake, --registry-rev)
  add        Add a dependency (<eco>/<pkg>) to nixpm.toml and install (supports --app)
  remove     Remove a dependency (<eco>/<pkg>) from nixpm.toml and re-sync (supports --app)
  apps       List monorepo apps declared under [apps.<name>] and their install status
  affected   Compute monorepo apps affected by git diff (--base, --json)
  registry   Manage registry pins & format/lint v3 shards (list | add | remove | fmt | check | affected)
  override   Surgically override a transitive package from another registry, local patch, or --features
  build      Compile local project or --app/--affected targets in parallel (-j) with incremental WS cache
  test       Run native unit tests (node --test, go tool testing.Main, rustc --test) with zero PMs
  task       Run named tasks under [tasks] or [apps.<name>.tasks] (--app, --affected, -j)
  run        Build & execute a project or --app target (or installed --bin)
  check      Validate manifests, workspace graphs, entry paths, and nixpm.lock drift for CI
  package    Build a hermetic /nix/store runtime derivation or nix2container OCI image (--oci)
  env        Print shell exports for pinned toolchains & shims (eval "$(nixpm env [--app <name>])")
  exec       Run a command inside the nixpm toolchain + shim environment (supports --app)

DISCOVERY & INSPECTION:
  search     Search the universal shared registry catalog (instant pure-eval)
  info       Show package metadata from the universal registry
  graph      Display the unified multi-language dependency graph
  doctor     Audit store integrity, ABI v1 conformance, and zero-copy disk savings

BINARY CACHE & PUBLISHING:
  cache      Manage shared Nix binary caches (setup | push | pull | status)
  ingest     Auto-ingest an upstream package (npm:, gomod:, crate:) with verified Nix SRI hash
  publish    Scaffold, verify hermetically, and prepare a compact shard PR for the shared registry

PURE-NIX CI / SANDBOX HELPERS:
  go-closures Compute per-binary local package & //go:embed closures JSON for nixpm.lib.go.scopeSrc
  go-compile  Compile & link Go targets against a precompiled -importcfg (pruned to reachable closure)
  go-test     Run hermetic Go tests against a precompiled -importcfg with 0 external recompilation
  go-vendor   Materialize zero-copy vendor/, vendor/modules.txt, and synthetic go.mod outside .nixpm/

Run 'nixpm <command> --help' for details on any command.
`)
}

// findProjectDir finds the nearest root directory containing a root nixpm.toml
// (skipping split child `[app]` manifests inside monorepo subdirectories so running
// commands inside `apps/web/` resolves the monorepo root and auto-detects the app!).
func findProjectDir() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := cwd
	var fallbackChildDir string
	for {
		cand := filepath.Join(dir, manifest.ManifestFilename)
		if _, err := os.Stat(cand); err == nil {
			if !manifest.IsChildAppManifest(cand) {
				return dir, nil
			}
			if fallbackChildDir == "" {
				fallbackChildDir = dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			if fallbackChildDir != "" {
				return fallbackChildDir, nil
			}
			return "", fmt.Errorf("no %s found in %s or any parent directory (run 'nixpm init')", manifest.ManifestFilename, cwd)
		}
		dir = parent
	}
}

func parseEcoPkg(spec string) (string, string, error) {
	parts := strings.SplitN(spec, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("expected <ecosystem>/<package> (e.g. rust/slugify, js/logfmt, go/logger), got %q", spec)
	}
	eco := parts[0]
	switch eco {
	case "js", "go", "rust":
		return eco, parts[1], nil
	default:
		return "", "", fmt.Errorf("unsupported ecosystem %q (supported: js, go, rust)", eco)
	}
}

// reorderFlags moves --flag / --flag=val tokens ahead of positional arguments so
// Go's stdlib flag.FlagSet accepts natural CLI order like:
//   nixpm override rust/hexutil --registry hotfix
func reorderFlags(args []string, boolFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && !boolFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}
