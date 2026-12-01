package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/shim"
)

// resolveTargetApps resolves which monorepo apps a command should operate on:
//   - If --all is set: all [apps.*] in nixpm.toml
//   - Else if --app a,b is given: those exact apps (error if any unknown)
//   - Else if cwd is inside an app's `dir`: auto-scope to that single app!
//   - Else: all [apps.*] in nixpm.toml
//
// Returns (nil, false, nil) when the manifest has no [apps.*] (legacy/single-project mode).
func resolveTargetApps(m *manifest.Manifest, projectDir string, appFlag string, allFlag bool) ([]*manifest.AppConfig, bool, error) {
	requested := splitCSV(appFlag)
	if !m.HasApps() {
		if len(requested) > 0 {
			return nil, false, fmt.Errorf("--app %q specified, but no [apps.<name>] sections exist in %s", appFlag, manifest.ManifestFilename)
		}
		return nil, false, nil
	}

	if allFlag {
		var all []*manifest.AppConfig
		for _, name := range m.AppNames() {
			all = append(all, m.Apps[name])
		}
		return all, false, nil
	}

	if len(requested) > 0 {
		seen := make(map[string]bool)
		var out []*manifest.AppConfig
		for _, name := range requested {
			if seen[name] {
				continue
			}
			app, ok := m.GetApp(name)
			if !ok {
				return nil, false, fmt.Errorf("unknown app %q in %s (available: %s)", name, manifest.ManifestFilename, strings.Join(m.AppNames(), ", "))
			}
			seen[name] = true
			out = append(out, app)
		}
		return out, len(out) < len(m.Apps), nil
	}

	// Auto-detect app from current working directory!
	if cwd, err := os.Getwd(); err == nil {
		if detected := m.DetectAppForDir(projectDir, cwd); detected != "" {
			app := m.Apps[detected]
			return []*manifest.AppConfig{app}, len(m.Apps) > 1, nil
		}
	}

	var all []*manifest.AppConfig
	for _, name := range m.AppNames() {
		all = append(all, m.Apps[name])
	}
	return all, false, nil
}

// resolveTargetAppsWithAffected extends resolveTargetApps with `--affected` git-diff scoping.
func resolveTargetAppsWithAffected(m *manifest.Manifest, projectDir, appFlag string, affectedFlag bool, baseRef string, allFlag bool) ([]*manifest.AppConfig, bool, error) {
	if affectedFlag {
		if !m.HasApps() {
			return nil, false, fmt.Errorf("--affected requires [apps.<name>] sections in %s", manifest.ManifestFilename)
		}
		if baseRef == "" {
			baseRef = "HEAD"
		}
		changed, err := detectChangedFiles(projectDir, baseRef, true)
		if err != nil {
			return nil, false, err
		}
		apps, _ := computeAffectedApps(m, changed)
		return apps, len(apps) < len(m.Apps), nil
	}
	return resolveTargetApps(m, projectDir, appFlag, allFlag)
}

// resolveSingleApp resolves a single app for commands that target exactly one app (run, env, exec, add, remove).
// Returns (nil, nil) if the project has no [apps.*] and no --app was requested.
func resolveSingleApp(m *manifest.Manifest, projectDir string, appFlag string, requireIfMulti bool) (*manifest.AppConfig, error) {
	if !m.HasApps() {
		if strings.TrimSpace(appFlag) != "" {
			return nil, fmt.Errorf("--app %q specified, but no [apps.<name>] sections exist in %s", appFlag, manifest.ManifestFilename)
		}
		return nil, nil
	}
	if strings.TrimSpace(appFlag) != "" {
		app, ok := m.GetApp(strings.TrimSpace(appFlag))
		if !ok {
			return nil, fmt.Errorf("unknown app %q in %s (available: %s)", appFlag, manifest.ManifestFilename, strings.Join(m.AppNames(), ", "))
		}
		return app, nil
	}
	if cwd, err := os.Getwd(); err == nil {
		if detected := m.DetectAppForDir(projectDir, cwd); detected != "" {
			return m.Apps[detected], nil
		}
	}
	if len(m.Apps) == 1 {
		return m.Apps[m.AppNames()[0]], nil
	}
	if requireIfMulti {
		return nil, fmt.Errorf("monorepo defines %d apps (%s); specify --app <name> or run from inside an app directory",
			len(m.Apps), strings.Join(m.AppNames(), ", "))
	}
	return nil, nil
}

// cmdApps lists all apps declared under [apps.<name>] in a monorepo, showing their
// language, directory, direct dependency count, workspace libs, and local install status.
func cmdApps(args []string) error {
	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}
	if !m.HasApps() {
		fmt.Printf("No [apps.<name>] defined in %s (single-project mode).\n", manifest.ManifestFilename)
		return nil
	}

	cwd, _ := os.Getwd()
	detected := m.DetectAppForDir(dir, cwd)

	fmt.Printf("%-18s %-6s %-22s %-8s %-10s %s\n", "APP", "LANG", "DIR", "DEPS", "INSTALLED", "WORKSPACE")
	fmt.Printf("%-18s %-6s %-22s %-8s %-10s %s\n",
		strings.Repeat("-", 18), strings.Repeat("-", 6), strings.Repeat("-", 22),
		strings.Repeat("-", 8), strings.Repeat("-", 10), strings.Repeat("-", 24))
	for _, name := range m.AppNames() {
		app := m.Apps[name]
		depCount := 0
		if eff, err := m.EffectiveDepsForApp(app); err == nil {
			for _, list := range eff {
				depCount += len(list)
			}
		}
		installed := "no"
		if _, err := os.Stat(filepath.Join(shim.AppShimDir(dir, name), "env.sh")); err == nil {
			installed = "yes"
		}
		label := name
		if name == detected {
			label = name + " *"
		}
		wsStr := strings.Join(app.Workspace, ", ")
		if wsStr == "" {
			wsStr = "-"
		}
		lang := app.Lang
		if lang == "" {
			lang = strings.Join(m.ActiveEcosystemsForApp(app), ",")
		}
		fmt.Printf("%-18s %-6s %-22s %-8d %-10s %s\n", label, lang, app.Dir, depCount, installed, wsStr)
	}
	return nil
}
