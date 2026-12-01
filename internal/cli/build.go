package cli

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/shim"
)

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	onlyJS := fs.Bool("js", false, "Build only the JS/TS target")
	onlyGo := fs.Bool("go", false, "Build only the Go target")
	onlyRust := fs.Bool("rust", false, "Build only the Rust target")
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
	if _, err := os.Stat(filepath.Join(dir, shim.NixpmDir)); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	explicit := *onlyJS || *onlyGo || *onlyRust
	builtAny := false

	if (!explicit && m.Build.JS.Entry != "") || *onlyJS {
		if m.Build.JS.Entry == "" {
			return fmt.Errorf("[build.js].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildJS(dir, m); err != nil {
			return err
		}
		builtAny = true
	}

	if (!explicit && m.Build.Go.Entry != "") || *onlyGo {
		if m.Build.Go.Entry == "" {
			return fmt.Errorf("[build.go].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildGo(dir, m); err != nil {
			return err
		}
		builtAny = true
	}

	if (!explicit && m.Build.Rust.Entry != "") || *onlyRust {
		if m.Build.Rust.Entry == "" {
			return fmt.Errorf("[build.rust].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildRust(dir, m); err != nil {
			return err
		}
		builtAny = true
	}

	if !builtAny {
		return fmt.Errorf("no [build.<js|go|rust>] targets configured in %s", manifest.ManifestFilename)
	}
	return nil
}

func buildJS(dir string, m *manifest.Manifest) error {
	start := time.Now()
	binDir := filepath.Join(dir, shim.NixpmDir, "bin")

	if m.Build.JS.TypeScript {
		tscBin := filepath.Join(binDir, "tsc")
		tsconfig := filepath.Join(dir, "tsconfig.json")
		var cmd *exec.Cmd
		if _, err := os.Stat(tsconfig); err == nil {
			cmd = exec.Command(tscBin, "-p", tsconfig)
		} else {
			outDir := m.Build.JS.OutDir
			if outDir == "" {
				outDir = "dist"
			}
			cmd = exec.Command(tscBin,
				"--target", "ES2022",
				"--module", "NodeNext",
				"--moduleResolution", "NodeNext",
				"--strict",
				"--skipLibCheck",
				"--outDir", filepath.Join(dir, outDir),
				filepath.Join(dir, m.Build.JS.Entry),
			)
		}
		cmd.Dir = dir
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("tsc build failed: %w", err)
		}
		fmt.Printf("nixpm build [js/ts]: type-checked & compiled via pinned tsc in %s\n", time.Since(start).Round(time.Millisecond))
		return nil
	}

	nodeBin := filepath.Join(binDir, "node")
	entryPath := filepath.Join(dir, m.Build.JS.Entry)
	cmd := exec.Command(nodeBin, "--check", entryPath)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("node syntax check failed: %w", err)
	}
	fmt.Printf("nixpm build [js]: verified %s via pinned node in %s\n", m.Build.JS.Entry, time.Since(start).Round(time.Millisecond))
	return nil
}

func buildGo(dir string, m *manifest.Manifest) error {
	start := time.Now()
	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	goBin := filepath.Join(nixpmDir, "bin", "go")
	goCompileBin := filepath.Join(nixpmDir, "bin", "nixpm-go-compile")
	compileCfg := filepath.Join(nixpmDir, "go", "importcfg.compile")
	linkCfg := filepath.Join(nixpmDir, "go", "importcfg.link")

	outRel := m.Build.Go.Output
	if outRel == "" {
		outRel = filepath.Join("bin", m.Project.Name)
	}
	outPath := filepath.Join(dir, outRel)
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	objDir := filepath.Join(nixpmDir, "go", "build")
	if err := os.MkdirAll(objDir, 0o755); err != nil {
		return err
	}

	env := append(os.Environ(), "GOPROXY=off", "CGO_ENABLED=0")

	// Multi-package Go build via pinned nixpm-go-compile (handles multi-pkg repos, .s asm, //go:embed!)
	if _, err := os.Stat(goCompileBin); err == nil && m.Build.Go.Module != "" {
		cmd := exec.Command(goCompileBin,
			"-go", goBin,
			"-module", m.Build.Go.Module,
			"-src", dir,
			"-out-lib", objDir,
			"-importcfg", compileCfg,
			"-link-main", m.Build.Go.Entry,
			"-link-out", outPath,
		)
		cmd.Dir = dir
		cmd.Env = env
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("nixpm-go-compile failed: %w", err)
		}
		fmt.Printf("nixpm build [go]: compiled & linked -> %s in %s (0 dependencies recompiled!)\n",
			outRel, time.Since(start).Round(time.Millisecond))
		return nil
	}

	entryPath := filepath.Join(dir, m.Build.Go.Entry)
	var goFiles []string
	fi, err := os.Stat(entryPath)
	if err != nil {
		return fmt.Errorf("go entry %q: %w", m.Build.Go.Entry, err)
	}
	if fi.IsDir() {
		entries, err := os.ReadDir(entryPath)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
				goFiles = append(goFiles, filepath.Join(entryPath, name))
			}
		}
		sort.Strings(goFiles)
	} else {
		goFiles = []string{entryPath}
	}
	if len(goFiles) == 0 {
		return fmt.Errorf("no .go source files found in %s", entryPath)
	}

	mainObj := filepath.Join(objDir, "main.a")

	// Step 1: `go tool compile` directly against pre-compiled /nix/store/*.a archives!
	compileArgs := append([]string{
		"tool", "compile",
		"-p", "main",
		"-complete",
		"-pack",
		"-importcfg", compileCfg,
		"-o", mainObj,
	}, goFiles...)
	c1 := exec.Command(goBin, compileArgs...)
	c1.Dir = dir
	c1.Env = env
	c1.Stdout = os.Stdout
	c1.Stderr = os.Stderr
	if err := c1.Run(); err != nil {
		return fmt.Errorf("go tool compile failed: %w", err)
	}

	// Step 2: `go tool link` directly against pre-compiled /nix/store/*.a archives!
	c2 := exec.Command(goBin, "tool", "link", "-importcfg", linkCfg, "-o", outPath, mainObj)
	c2.Dir = dir
	c2.Env = env
	c2.Stdout = os.Stdout
	c2.Stderr = os.Stderr
	if err := c2.Run(); err != nil {
		return fmt.Errorf("go tool link failed: %w", err)
	}

	fmt.Printf("nixpm build [go]: compiled & linked -> %s in %s (0 dependencies recompiled!)\n",
		outRel, time.Since(start).Round(time.Millisecond))
	return nil
}

func buildRust(dir string, m *manifest.Manifest) error {
	start := time.Now()
	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	rustcBin := filepath.Join(nixpmDir, "bin", "rustc")
	argsFile := filepath.Join(nixpmDir, "rust", "rustc.args")

	edition := m.Build.Rust.Edition
	if edition == "" {
		edition = "2021"
	}
	outRel := m.Build.Rust.Output
	if outRel == "" {
		outRel = filepath.Join("bin", m.Project.Name)
	}
	outPath := filepath.Join(dir, outRel)
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	rustcArgs := []string{
		"@" + argsFile,
		"--edition", edition,
	}
	if m.Build.Rust.OptLevel != "" {
		rustcArgs = append(rustcArgs, "-C", "opt-level="+m.Build.Rust.OptLevel)
	}
	if m.Build.Rust.CrateName != "" {
		rustcArgs = append(rustcArgs, "--crate-name", m.Build.Rust.CrateName)
	}
	rustcArgs = append(rustcArgs, filepath.Join(dir, m.Build.Rust.Entry), "-o", outPath)

	cmd := exec.Command(rustcBin, rustcArgs...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rustc build failed: %w", err)
	}

	fmt.Printf("nixpm build [rust]: compiled & linked -> %s in %s (0 crates recompiled!)\n",
		outRel, time.Since(start).Round(time.Millisecond))
	return nil
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	runJS := fs.Bool("js", false, "Run the JS/TS target")
	runGo := fs.Bool("go", false, "Build & run the Go target")
	runRust := fs.Bool("rust", false, "Build & run the Rust target")
	binName := fs.String("bin", "", "Run an installed package binary from .nixpm/bin/<name>")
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
	if _, err := os.Stat(nixpmDir); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	passArgs := fs.Args()

	// Run a package CLI binary from .nixpm/bin/
	if *binName != "" {
		target := filepath.Join(nixpmDir, "bin", *binName)
		if _, err := os.Stat(target); err != nil {
			return fmt.Errorf("binary %q not found in .nixpm/bin/", *binName)
		}
		return execPassthrough(dir, nixpmDir, target, passArgs)
	}

	// Infer single target if no ecosystem flag was given
	if !*runJS && !*runGo && !*runRust {
		var configured []string
		if m.Build.JS.Entry != "" {
			configured = append(configured, "js")
		}
		if m.Build.Go.Entry != "" {
			configured = append(configured, "go")
		}
		if m.Build.Rust.Entry != "" {
			configured = append(configured, "rust")
		}
		if len(configured) == 0 {
			return fmt.Errorf("no build targets configured in %s (or specify --bin <name>)", manifest.ManifestFilename)
		}
		if len(configured) > 1 {
			return fmt.Errorf("multiple build targets configured (%s); specify --js, --go, or --rust", strings.Join(configured, ", "))
		}
		switch configured[0] {
		case "js":
			*runJS = true
		case "go":
			*runGo = true
		case "rust":
			*runRust = true
		}
	}

	if *runJS {
		entry := filepath.Join(dir, m.Build.JS.Entry)
		if m.Build.JS.TypeScript {
			if err := buildJS(dir, m); err != nil {
				return err
			}
			outDir := m.Build.JS.OutDir
			if outDir == "" {
				outDir = "dist"
			}
			base := strings.TrimSuffix(filepath.Base(m.Build.JS.Entry), ".ts") + ".js"
			entry = filepath.Join(dir, outDir, base)
		}
		nodeBin := filepath.Join(nixpmDir, "bin", "node")
		return execPassthrough(dir, nixpmDir, nodeBin, append([]string{entry}, passArgs...))
	}

	if *runGo {
		if err := buildGo(dir, m); err != nil {
			return err
		}
		outRel := m.Build.Go.Output
		if outRel == "" {
			outRel = filepath.Join("bin", m.Project.Name)
		}
		return execPassthrough(dir, nixpmDir, filepath.Join(dir, outRel), passArgs)
	}

	if *runRust {
		if err := buildRust(dir, m); err != nil {
			return err
		}
		outRel := m.Build.Rust.Output
		if outRel == "" {
			outRel = filepath.Join("bin", m.Project.Name)
		}
		return execPassthrough(dir, nixpmDir, filepath.Join(dir, outRel), passArgs)
	}

	return nil
}

func execPassthrough(dir, nixpmDir, binary string, args []string) error {
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Env = buildShimEnv(nixpmDir)
	return cmd.Run()
}

func buildShimEnv(nixpmDir string) []string {
	env := os.Environ()
	binDir := filepath.Join(nixpmDir, "bin")
	updated := make([]string, 0, len(env)+6)
	pathSet := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			updated = append(updated, "PATH="+binDir+":"+strings.TrimPrefix(kv, "PATH="))
			pathSet = true
		} else {
			updated = append(updated, kv)
		}
	}
	if !pathSet {
		updated = append(updated, "PATH="+binDir)
	}
	updated = append(updated,
		"NIXPM_ROOT="+nixpmDir,
		"GOPROXY=off",
		"CGO_ENABLED=0",
		"NIXPM_RUSTC_ARGS="+filepath.Join(nixpmDir, "rust", "rustc.args"),
		"NIXPM_GO_IMPORTCFG="+filepath.Join(nixpmDir, "go", "importcfg.compile"),
		"NIXPM_GO_LINKCFG="+filepath.Join(nixpmDir, "go", "importcfg.link"),
	)
	return updated
}
