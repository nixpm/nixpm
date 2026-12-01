package cli

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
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

	bin := args[0]
	// Prefer pinned toolchain / package binary in <nixpmDir>/bin/
	cand := filepath.Join(nixpmDir, "bin", bin)
	if _, err := os.Stat(cand); err == nil {
		bin = cand
	}

	cmd := exec.Command(bin, args[1:]...)
	cmd.Dir = workDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Env = buildShimEnv(nixpmDir)
	return cmd.Run()
}
