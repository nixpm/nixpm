package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
)

type affectedReport struct {
	Base         string              `json:"base"`
	ChangedFiles []string            `json:"changedFiles"`
	Apps         []string            `json:"apps"`
	Reasons      map[string][]string `json:"reasons"`
}

func cmdAffected(args []string) error {
	fs := flag.NewFlagSet("affected", flag.ContinueOnError)
	baseRef := fs.String("base", "HEAD", "Git base ref to diff against (e.g. origin/main, HEAD~1)")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON (ideal for GitHub Actions matrix CI)")
	pathsCSV := fs.String("paths", "", "Explicit comma-separated changed file paths (overrides git diff)")
	noWorkingTree := fs.Bool("no-working-tree", false, "Only compare git commits (<base>...HEAD), ignoring unstaged/untracked files")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"json": true, "no-working-tree": true})); err != nil {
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
	if !m.HasApps() {
		return fmt.Errorf("no [apps.<name>] defined in %s", manifest.ManifestFilename)
	}

	var changed []string
	if strings.TrimSpace(*pathsCSV) != "" {
		changed = splitCSV(*pathsCSV)
	} else {
		changed, err = detectChangedFiles(dir, *baseRef, !*noWorkingTree)
		if err != nil {
			return err
		}
	}

	apps, reasons := computeAffectedApps(m, changed)
	appNames := make([]string, 0, len(apps))
	for _, a := range apps {
		appNames = append(appNames, a.Name)
	}

	if *asJSON {
		rep := affectedReport{
			Base:         *baseRef,
			ChangedFiles: changed,
			Apps:         appNames,
			Reasons:      reasons,
		}
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(data))
		return nil
	}

	if len(appNames) == 0 {
		fmt.Printf("No apps affected (compared against %s, %d changed files).\n", *baseRef, len(changed))
		return nil
	}
	fmt.Printf("Affected apps (%d/%d, base=%s):\n", len(appNames), len(m.Apps), *baseRef)
	for _, name := range appNames {
		fmt.Printf("  - %-18s (%s)\n", name, strings.Join(reasons[name], "; "))
	}
	return nil
}

func detectChangedFiles(projectDir, baseRef string, includeWorkingTree bool) ([]string, error) {
	seen := make(map[string]bool)
	addLines := func(raw string) {
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				seen[filepath.ToSlash(filepath.Clean(line))] = true
			}
		}
	}

	if baseRef != "" && baseRef != "HEAD" {
		// Committed changes between baseRef and HEAD
		cmd := exec.Command("git", "-C", projectDir, "diff", "--name-only", baseRef+"...HEAD")
		var out, stderr bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			// Fallback to two-dot diff (e.g. commit hash without merge-base)
			cmd2 := exec.Command("git", "-C", projectDir, "diff", "--name-only", baseRef, "HEAD")
			out.Reset()
			stderr.Reset()
			cmd2.Stdout = &out
			cmd2.Stderr = &stderr
			if err2 := cmd2.Run(); err2 != nil {
				return nil, fmt.Errorf("git diff against %q failed: %w (%s)", baseRef, err2, strings.TrimSpace(stderr.String()))
			}
		}
		addLines(out.String())
	}

	if includeWorkingTree {
		// Staged + unstaged changes vs HEAD
		cmd := exec.Command("git", "-C", projectDir, "diff", "--name-only", "HEAD")
		if out, err := cmd.Output(); err == nil {
			addLines(string(out))
		}
		// Untracked non-ignored files
		cmdU := exec.Command("git", "-C", projectDir, "ls-files", "--others", "--exclude-standard")
		if out, err := cmdU.Output(); err == nil {
			addLines(string(out))
		}
	}

	res := make([]string, 0, len(seen))
	for f := range seen {
		res = append(res, f)
	}
	sort.Strings(res)
	return res, nil
}

func computeAffectedApps(m *manifest.Manifest, changedFiles []string) ([]*manifest.AppConfig, map[string][]string) {
	reasons := make(map[string][]string)
	reasonSeen := make(map[string]map[string]bool)
	addReason := func(appName, why string) {
		if reasonSeen[appName] == nil {
			reasonSeen[appName] = make(map[string]bool)
		}
		if !reasonSeen[appName][why] {
			reasonSeen[appName][why] = true
			reasons[appName] = append(reasons[appName], why)
		}
	}

	// Precompute each app's transitive workspace path sets (JS, Go, Rust)
	type wsPathRef struct {
		label string
		path  string
	}
	appWSPaths := make(map[string][]wsPathRef, len(m.Apps))
	for _, name := range m.AppNames() {
		app := m.Apps[name]
		if jws, err := m.JSWorkspaceForApp(app); err == nil {
			for _, jm := range jws {
				appWSPaths[name] = append(appWSPaths[name], wsPathRef{label: "js:" + jm.Name, path: filepath.ToSlash(filepath.Clean(jm.Path))})
			}
		}
		if gws, err := m.GoWorkspaceForApp(app); err == nil {
			for _, gm := range gws {
				appWSPaths[name] = append(appWSPaths[name], wsPathRef{label: "go:" + gm.Module, path: filepath.ToSlash(filepath.Clean(gm.Path))})
			}
		}
		if rws, err := m.RustWorkspaceForApp(app); err == nil {
			for _, rm := range rws {
				appWSPaths[name] = append(appWSPaths[name], wsPathRef{label: "rust:" + rm.Name, path: filepath.ToSlash(filepath.Clean(rm.Path))})
			}
		}
	}

	for _, rawFile := range changedFiles {
		f := filepath.ToSlash(filepath.Clean(rawFile))
		if f == "" || f == "." || isGeneratedBuildPath(f) {
			continue
		}
		if f == manifest.ManifestFilename {
			for _, name := range m.AppNames() {
				addReason(name, "root nixpm.toml changed")
			}
			continue
		}

		for _, name := range m.AppNames() {
			app := m.Apps[name]
			if app.SourceFile != "" && f == filepath.ToSlash(filepath.Clean(app.SourceFile)) {
				addReason(name, "manifest:"+f)
				continue
			}
			appDir := filepath.ToSlash(filepath.Clean(app.Dir))
			if appDir != "" && appDir != "." && (f == appDir || strings.HasPrefix(f, appDir+"/")) {
				addReason(name, "dir:"+appDir)
			}
			for _, ws := range appWSPaths[name] {
				if ws.path != "" && ws.path != "." && (f == ws.path || strings.HasPrefix(f, ws.path+"/")) {
					addReason(name, "workspace:"+ws.label)
				}
			}
		}
	}

	var out []*manifest.AppConfig
	for _, name := range m.AppNames() {
		if len(reasons[name]) > 0 {
			sort.Strings(reasons[name])
			out = append(out, m.Apps[name])
		}
	}
	return out, reasons
}

func isGeneratedBuildPath(relSlash string) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		switch seg {
		case ".nixpm", "node_modules", "dist", "bin", "target":
			return true
		}
	}
	return false
}
