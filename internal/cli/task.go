package cli

import (
	"bytes"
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

// cmdTask runs named tasks declared under [tasks] or [apps.<name>.tasks] inside
// the exact pinned toolchain & shim environment (supports --app, --affected, --all, and -j!).
func cmdTask(args []string) error {
	// Split optional `-- <extraArgs...>` before flag parsing
	var mainArgs, extraArgs []string
	for i, a := range args {
		if a == "--" {
			mainArgs = args[:i]
			extraArgs = args[i+1:]
			break
		}
	}
	if mainArgs == nil {
		mainArgs = args
	}

	fs := flag.NewFlagSet("task", flag.ContinueOnError)
	appFlag := fs.String("app", "", "Run task for specific monorepo app(s), comma-separated")
	affected := fs.Bool("affected", false, "Run task ONLY for apps affected by git changes")
	baseRef := fs.String("base", "HEAD", "Git base ref for --affected")
	allApps := fs.Bool("all", false, "Run task across all apps that define it")
	jobs := fs.Int("j", 0, "Parallel concurrency across apps (default: NumCPU)")
	listFlag := fs.Bool("list", false, "List configured tasks")
	if err := fs.Parse(reorderFlags(mainArgs, map[string]bool{"affected": true, "all": true, "list": true})); err != nil {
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

	if *listFlag {
		return listTasks(m)
	}

	if fs.NArg() < 1 {
		return fmt.Errorf("usage: nixpm task <name> [--app <a,b> | --affected | --all] [-j <N>] [-- args...]")
	}
	taskName := fs.Arg(0)

	// Multi-app monorepo mode
	if m.HasApps() {
		targetApps, _, err := resolveTargetAppsWithAffected(m, dir, *appFlag, *affected, *baseRef, *allApps)
		if err != nil {
			return err
		}
		if *affected && len(targetApps) == 0 {
			fmt.Printf("nixpm task %q: no apps affected (base=%s).\n", taskName, *baseRef)
			return nil
		}

		// Filter to apps that define `taskName` (unless a specific --app explicitly lacks it!)
		var matching []*manifest.AppConfig
		for _, app := range targetApps {
			if _, ok := app.Tasks[taskName]; ok {
				matching = append(matching, app)
			} else if strings.TrimSpace(*appFlag) != "" {
				return fmt.Errorf("app %q does not define task %q", app.Name, taskName)
			}
		}

		if len(matching) == 0 {
			// Fall back to root [tasks] if defined and not restricted to an app
			if rootCmd, ok := m.Tasks[taskName]; ok && strings.TrimSpace(*appFlag) == "" {
				return runSingleTask(dir, filepath.Join(dir, shim.NixpmDir), "root", taskName, rootCmd, extraArgs, false)
			}
			return fmt.Errorf("no app defines task %q (run 'nixpm task --list')", taskName)
		}

		parallel := len(matching) > 1 && *jobs != 1
		return runAppsConcurrently(matching, *jobs, func(app *manifest.AppConfig) error {
			shimDir := shim.AppShimDir(dir, app.Name)
			if _, err := os.Stat(shimDir); err != nil {
				return fmt.Errorf("app %q shims not assembled yet — run 'nixpm install --app %s' first", app.Name, app.Name)
			}
			workDir := dir
			if app.Dir != "" && app.Dir != "." {
				workDir = filepath.Join(dir, app.Dir)
			}
			return runSingleTask(workDir, shimDir, app.Name, taskName, app.Tasks[taskName], extraArgs, parallel)
		})
	}

	// Single-project root [tasks]
	cmdStr, ok := m.Tasks[taskName]
	if !ok {
		return fmt.Errorf("task %q not defined under [tasks] in %s", taskName, manifest.ManifestFilename)
	}
	return runSingleTask(dir, filepath.Join(dir, shim.NixpmDir), m.Project.Name, taskName, cmdStr, extraArgs, false)
}

func listTasks(m *manifest.Manifest) error {
	count := 0
	if len(m.Tasks) > 0 {
		fmt.Println("Root [tasks]:")
		keys := make([]string, 0, len(m.Tasks))
		for k := range m.Tasks {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("  %-18s %s\n", k, m.Tasks[k])
			count++
		}
	}
	for _, appName := range m.AppNames() {
		app := m.Apps[appName]
		if len(app.Tasks) == 0 {
			continue
		}
		fmt.Printf("App [%s]:\n", appName)
		keys := make([]string, 0, len(app.Tasks))
		for k := range app.Tasks {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("  %-18s %s\n", k, app.Tasks[k])
			count++
		}
	}
	if count == 0 {
		fmt.Println("No tasks configured.")
	}
	return nil
}

func runSingleTask(workDir, shimDir, label, taskName, cmdStr string, extraArgs []string, buffered bool) error {
	start := time.Now()
	fullCmd := cmdStr
	if len(extraArgs) > 0 {
		quoted := make([]string, len(extraArgs))
		for i, a := range extraArgs {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		fullCmd += " " + strings.Join(quoted, " ")
	}

	cmd := exec.Command("sh", "-c", fullCmd)
	cmd.Dir = workDir
	cmd.Env = buildShimEnv(shimDir)

	if buffered {
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
			if line != "" {
				fmt.Printf("[%s:%s] %s\n", label, taskName, line)
			}
		}
		if err != nil {
			return fmt.Errorf("task %q failed: %w", taskName, err)
		}
	} else {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Stdin = os.Stdin
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("task %q failed: %w", taskName, err)
		}
	}
	fmt.Printf("nixpm task [%s:%s]: passed in %s\n", label, taskName, time.Since(start).Round(time.Millisecond))
	return nil
}
