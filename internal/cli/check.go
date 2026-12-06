package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

// cmdCheck validates nixpm.toml (and included split manifests), workspace acyclicity,
// app entry/dir paths, registry references, and nixpm.lock drift for PR CI gates.
func cmdCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	strict := fs.Bool("strict", true, "Require nixpm.lock to exist and be completely in sync with nixpm.toml")
	verifyStore := fs.Bool("verify-store", false, "Also verify every locked /nix/store path exists locally and matches ABI v1")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"strict": true, "verify-store": true})); err != nil {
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

	var errs []string
	addErr := func(format string, a ...any) {
		errs = append(errs, fmt.Sprintf(format, a...))
	}

	// 1. Validate registry & security config
	regs := m.AllRegistries()
	if regs["default"] == "" {
		addErr("missing [registry].url or [registries].default")
	}
	if _, _, err := m.Security.EffectiveMinReleaseAge("", false); err != nil {
		addErr("[security].min_release_age: %v", err)
	}

	// 2. Validate workspace graphs (acyclicity + existing paths)
	if len(m.Workspace.JS) > 0 {
		if _, err := topoSortJSWorkspace(m.Workspace.JS); err != nil {
			addErr("%v", err)
		}
		for _, ws := range m.Workspace.JS {
			if _, err := os.Stat(filepath.Join(dir, ws.Path)); err != nil {
				addErr("[workspace.js].%s: path %q does not exist", ws.Name, ws.Path)
			}
		}
	}
	if len(m.Workspace.Go) > 0 {
		if _, err := topoSortGoWorkspace(m.Workspace.Go); err != nil {
			addErr("%v", err)
		}
		for _, ws := range m.Workspace.Go {
			if _, err := os.Stat(filepath.Join(dir, ws.Path)); err != nil {
				addErr("[workspace.go].%s: path %q does not exist", ws.Module, ws.Path)
			}
		}
	}
	if len(m.Workspace.Rust) > 0 {
		if _, err := topoSortRustWorkspace(m.Workspace.Rust); err != nil {
			addErr("%v", err)
		}
		for _, ws := range m.Workspace.Rust {
			if _, err := os.Stat(filepath.Join(dir, ws.Path)); err != nil {
				addErr("[workspace.rust].%s: path %q does not exist", ws.Name, ws.Path)
			}
		}
	}

	// 3. Validate overrides & root deps reference valid registries / private paths
	validateDep := func(scope, eco string, d manifest.DepSpec) {
		if d.IsPrivate() {
			if d.Path != "" {
				absPath := d.Path
				if !filepath.IsAbs(absPath) {
					absPath = filepath.Join(dir, absPath)
				}
				fi, err := os.Stat(absPath)
				if err != nil || !fi.IsDir() {
					addErr("%s.%s: private package path %q does not exist", scope, d.Key, d.Path)
				} else {
					_, hasToml := os.Stat(filepath.Join(absPath, "nixpm-pkg.toml"))
					_, hasNix := os.Stat(filepath.Join(absPath, "package.nix"))
					if hasToml != nil && hasNix != nil {
						addErr("%s.%s: private package path %q must contain 'nixpm-pkg.toml' or 'package.nix'", scope, d.Key, d.Path)
					}
				}
			}
			return
		}
		if d.Registry != "" && regs[d.Registry] == "" {
			addErr("%s.%s references unknown registry %q", scope, d.Key, d.Registry)
		}
	}
	for _, eco := range []string{"js", "go", "rust"} {
		for _, d := range m.Deps[eco] {
			validateDep(fmt.Sprintf("[deps.%s]", eco), eco, d)
		}
		for _, ov := range m.Overrides[eco] {
			if ov.Registry != "" && regs[ov.Registry] == "" {
				addErr("[overrides.%s].%s references unknown registry %q", eco, ov.Target, ov.Registry)
			}
		}
	}

	// 4. Validate each app's dir, entry, workspace refs, and dep registries
	for _, appName := range m.AppNames() {
		app := m.Apps[appName]
		appDir := filepath.Join(dir, app.Dir)
		if _, err := os.Stat(appDir); err != nil {
			addErr("[apps.%s]: dir %q does not exist", appName, app.Dir)
		}
		if _, err := m.JSWorkspaceForApp(app); err != nil {
			addErr("%v", err)
		}
		if _, err := m.GoWorkspaceForApp(app); err != nil {
			addErr("%v", err)
		}
		if _, err := m.RustWorkspaceForApp(app); err != nil {
			addErr("%v", err)
		}
		if app.Build.JS.Entry != "" {
			if _, err := os.Stat(filepath.Join(appDir, app.Build.JS.Entry)); err != nil {
				addErr("[apps.%s]: JS entry %q not found", appName, filepath.Join(app.Dir, app.Build.JS.Entry))
			}
		}
		if app.Build.Go.Entry != "" {
			if _, err := os.Stat(filepath.Join(appDir, app.Build.Go.Entry)); err != nil {
				addErr("[apps.%s]: Go entry %q not found", appName, filepath.Join(app.Dir, app.Build.Go.Entry))
			}
		}
		if app.Build.Rust.Entry != "" {
			if _, err := os.Stat(filepath.Join(appDir, app.Build.Rust.Entry)); err != nil {
				addErr("[apps.%s]: Rust entry %q not found", appName, filepath.Join(app.Dir, app.Build.Rust.Entry))
			}
		}
		effDeps, err := m.EffectiveDepsForApp(app)
		if err != nil {
			addErr("%v", err)
		} else {
			for _, eco := range []string{"js", "go", "rust"} {
				for _, d := range effDeps[eco] {
					validateDep(fmt.Sprintf("[apps.%s.deps.%s]", appName, eco), eco, d)
				}
			}
		}
	}

	// 5. Lockfile drift check
	lf, lfErr := manifest.LoadLockfile(dir)
	if lfErr != nil {
		if *strict {
			addErr("missing or invalid %s (run 'nixpm install'): %v", manifest.LockfileFilename, lfErr)
		}
	} else {
		// Check overrides count/targets match
		wantOvs := []string{}
		for _, eco := range []string{"js", "go", "rust"} {
			for _, ov := range m.Overrides[eco] {
				wantOvs = append(wantOvs, fmt.Sprintf("%s/%s:%s:%s:%s", eco, ov.Target, ov.Registry, ov.Path, strings.Join(ov.Features, ",")))
			}
		}
		gotOvs := []string{}
		for _, ov := range lf.Overrides {
			gotOvs = append(gotOvs, fmt.Sprintf("%s/%s:%s:%s:%s", ov.Ecosystem, ov.Target, ov.SourceRegistry, ov.SourcePath, strings.Join(ov.Features, ",")))
		}
		sort.Strings(wantOvs)
		sort.Strings(gotOvs)
		if strings.Join(wantOvs, "|") != strings.Join(gotOvs, "|") {
			addErr("lockfile drift: [overrides] in %s do not match %s (run 'nixpm install')", manifest.ManifestFilename, manifest.LockfileFilename)
		}

		if m.HasApps() {
			pkgByID := make(map[string]manifest.LockedPackage, len(lf.Packages))
			for _, p := range lf.Packages {
				pkgByID[p.ID] = p
			}
			for _, appName := range m.AppNames() {
				app := m.Apps[appName]
				la, ok := lf.Apps[appName]
				if !ok {
					addErr("lockfile drift: app %q is declared in %s but missing from %s (run 'nixpm install --all')",
						appName, manifest.ManifestFilename, manifest.LockfileFilename)
					continue
				}
				effDeps, err := m.EffectiveDepsForApp(app)
				if err != nil {
					continue
				}
				wantDirects := []string{}
				for _, eco := range []string{"js", "go", "rust"} {
					for _, d := range effDeps[eco] {
						wantDirects = append(wantDirects, eco+"/"+d.Package)
					}
				}
				gotDirects := []string{}
				for _, d := range la.Directs {
					p := pkgByID[d.ID]
					name := p.Name
					if name == "" {
						// Fallback parse from eco/name@ver (use LastIndexByte for @ version slots like ansi-colors@2@2.0.0)
						rest := strings.TrimPrefix(d.ID, d.Ecosystem+"/")
						if at := strings.LastIndexByte(rest, '@'); at > 0 {
							name = rest[:at]
						}
					}
					gotDirects = append(gotDirects, d.Ecosystem+"/"+name)
				}
				sort.Strings(wantDirects)
				sort.Strings(gotDirects)
				if strings.Join(wantDirects, ",") != strings.Join(gotDirects, ",") {
					addErr("lockfile drift for app %q: manifest deps [%s] != locked deps [%s] (run 'nixpm install --app %s')",
						appName, strings.Join(wantDirects, ", "), strings.Join(gotDirects, ", "), appName)
				}
			}
			for lockedAppName := range lf.Apps {
				if _, exists := m.Apps[lockedAppName]; !exists {
					addErr("lockfile drift: stale app %q in %s is no longer in %s (run 'nixpm install --all')",
						lockedAppName, manifest.LockfileFilename, manifest.ManifestFilename)
				}
			}
		} else {
			wantDirects := []string{}
			for _, eco := range []string{"js", "go", "rust"} {
				for _, d := range m.Deps[eco] {
					wantDirects = append(wantDirects, eco+"/"+d.Package)
				}
			}
			gotDirects := []string{}
			for _, p := range lf.Packages {
				if p.Direct {
					gotDirects = append(gotDirects, p.Ecosystem+"/"+p.Name)
				}
			}
			sort.Strings(wantDirects)
			sort.Strings(gotDirects)
			if strings.Join(wantDirects, ",") != strings.Join(gotDirects, ",") {
				addErr("lockfile drift: manifest deps [%s] != locked deps [%s] (run 'nixpm install')",
					strings.Join(wantDirects, ", "), strings.Join(gotDirects, ", "))
			}
		}

		if *verifyStore {
			hostSys, _ := nix.NewRunner(nil, nil).CurrentSystem()
			if hostSys == "" {
				hostSys = lf.DefaultSystem()
			}
			for _, p := range lf.Packages {
				sp := p.StorePathFor(hostSys)
				if sp == "" {
					addErr("store integrity: %s has no locked store path for %s", p.ID, hostSys)
					continue
				}
				if _, err := nix.LoadPkgManifest(sp); err != nil {
					addErr("store integrity: %s (%s): %v", p.ID, sp, err)
				}
			}
		}
	}

	if len(errs) > 0 {
		fmt.Printf("nixpm check FAILED with %d issue(s):\n", len(errs))
		for _, e := range errs {
			fmt.Printf("  - %s\n", e)
		}
		return fmt.Errorf("check failed (%d issue(s))", len(errs))
	}

	fmt.Printf("nixpm check: OK (project=%s, apps=%d, workspaces=%d js/%d go/%d rust, lockfile in sync)\n",
		m.Project.Name, len(m.Apps), len(m.Workspace.JS), len(m.Workspace.Go), len(m.Workspace.Rust))
	return nil
}
