package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"nixpm.dev/nixpm/internal/shim"
)

func cmdEnv(args []string) error {
	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	envFile := filepath.Join(dir, shim.NixpmDir, "env.sh")
	data, err := os.ReadFile(envFile)
	if err != nil {
		return fmt.Errorf("reading %s (run 'nixpm install' first): %w", envFile, err)
	}
	fmt.Print(string(data))
	return nil
}

func cmdExec(args []string) error {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return fmt.Errorf("usage: nixpm exec -- <command> [args...]")
	}
	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	if _, err := os.Stat(nixpmDir); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	bin := args[0]
	// Prefer pinned toolchain / package binary in .nixpm/bin/
	cand := filepath.Join(nixpmDir, "bin", bin)
	if _, err := os.Stat(cand); err == nil {
		bin = cand
	}

	cmd := exec.Command(bin, args[1:]...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Env = buildShimEnv(nixpmDir)
	return cmd.Run()
}
