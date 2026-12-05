package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/shim"
)

func cmdEnv(args []string) error {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	appFlag := fs.String("app", "", "Print shell exports for a specific monorepo app (auto-detected from cwd)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}

	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	if m.HasApps() || *appFlag != "" {
		app, err := resolveSingleApp(m, dir, *appFlag, true)
		if err != nil {
			return err
		}
		nixpmDir = shim.AppShimDir(dir, app.Name)
	}

	envFile := filepath.Join(nixpmDir, "env.sh")
	data, err := os.ReadFile(envFile)
	if err != nil {
		return fmt.Errorf("reading %s (run 'nixpm install' first): %w", envFile, err)
	}
	fmt.Print(string(data))
	return nil
}

func cmdExec(args []string) error {
	appFlag := ""
	// Parse optional `--app <name>` before `--`
	for len(args) > 0 {
		if args[0] == "--" {
			args = args[1:]
			break
		}
		if args[0] == "--app" && len(args) >= 2 {
			appFlag = args[1]
			args = args[2:]
			continue
		}
		break
	}
	if len(args) == 0 {
		return fmt.Errorf("usage: nixpm exec [--app <name>] -- <command> [args...]")
	}
	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}

	workDir := dir
	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	if m.HasApps() || appFlag != "" {
		app, err := resolveSingleApp(m, dir, appFlag, true)
		if err != nil {
			return err
		}
		nixpmDir = shim.AppShimDir(dir, app.Name)
		if app.Dir != "" && app.Dir != "." {
			workDir = filepath.Join(dir, app.Dir)
		}
	}

	if _, err := os.Stat(nixpmDir); err != nil {
		return fmt.Errorf("shims not assembled yet (%s) — run 'nixpm install' first", nixpmDir)
	}

	env := buildShimEnv(nixpmDir)
	bin := args[0]

	// Fast path for JS CLI binaries: execve pinned `node <jsEntry> [args...]` directly
	// (1 execve instead of 4 — zero /bin/sh, zero dirname fork, preserves require.main === module!).
	if binsData, err := os.ReadFile(filepath.Join(nixpmDir, "js", "bins.json")); err == nil {
		var jsBins map[string]string
		if json.Unmarshal(binsData, &jsBins) == nil {
			if jsEntry, ok := jsBins[bin]; ok && jsEntry != "" {
				nodeLink := filepath.Join(nixpmDir, "bin", "node")
				if nodeTarget, err := filepath.EvalSymlinks(nodeLink); err == nil {
					argv := append([]string{nodeTarget, jsEntry}, args[1:]...)
					return replaceProcessWithExec(workDir, nodeTarget, argv, env)
				}
			}
		}
	}

	// Prefer pinned toolchain / package binary in <nixpmDir>/bin/
	cand := filepath.Join(nixpmDir, "bin", bin)
	if _, err := os.Stat(cand); err == nil {
		bin = cand
	}

	argv := append([]string{args[0]}, args[1:]...)
	return replaceProcessWithExec(workDir, bin, argv, env)
}
