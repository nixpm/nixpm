package cli

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

func resolveSearchRegistry(regFlag string) (string, error) {
	if regFlag != "" {
		if strings.HasPrefix(regFlag, ".") || strings.HasPrefix(regFlag, "/") {
			return "path:" + regFlag, nil
		}
		return regFlag, nil
	}
	if dir, err := findProjectDir(); err == nil {
		if m, err := manifest.Load(dir); err == nil {
			if ref, err := m.ResolveRegistryRef(dir); err == nil {
				return ref, nil
			}
		}
	}
	cwd, _ := os.Getwd()
	return detectLocalRegistry(cwd), nil
}

func cmdSearch(args []string) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	ecoFilter := fs.String("eco", "", "Filter by ecosystem: js | go | rust")
	regFlag := fs.String("registry", "", "Registry flake URL or local path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	query := strings.ToLower(strings.TrimSpace(strings.Join(fs.Args(), " ")))

	regRef, err := resolveSearchRegistry(*regFlag)
	if err != nil {
		return err
	}
	runner := nix.NewRunner(nil, nil)
	system, err := runner.CurrentSystem()
	if err != nil {
		return err
	}
	cat, err := runner.EvalCatalog(regRef, system)
	if err != nil {
		return err
	}

	ecos := []string{"js", "go", "rust"}
	if *ecoFilter != "" {
		ecos = []string{*ecoFilter}
	}

	var rows []nix.CatalogEntry
	for _, eco := range ecos {
		pkgs := cat[eco]
		names := make([]string, 0, len(pkgs))
		for n := range pkgs {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			entry := pkgs[n]
			haystack := strings.ToLower(entry.ID + " " + entry.Description + " " + entry.PackageName + " " + entry.ImportPath + " " + entry.CrateName)
			if query == "" || strings.Contains(haystack, query) {
				rows = append(rows, entry)
			}
		}
	}

	if len(rows) == 0 {
		fmt.Println("No matching packages found.")
		return nil
	}

	fmt.Printf("%-26s %-10s %-22s %s\n", "PACKAGE", "VERSION", "IMPORT / CRATE", "DESCRIPTION")
	fmt.Printf("%-26s %-10s %-22s %s\n", strings.Repeat("-", 26), strings.Repeat("-", 10), strings.Repeat("-", 22), strings.Repeat("-", 40))
	for _, r := range rows {
		id := fmt.Sprintf("%s/%s", r.Ecosystem, r.Name)
		imp := r.DefaultAlias
		if r.CrateType == "proc-macro" {
			imp += " (proc-macro)"
		}
		fmt.Printf("%-26s %-10s %-22s %s\n", id, r.Version, imp, r.Description)
	}
	fmt.Printf("\nTotal: %d packages in registry (%s)\n", len(rows), regRef)
	return nil
}

func cmdInfo(args []string) error {
	fs := flag.NewFlagSet("info", flag.ContinueOnError)
	regFlag := fs.String("registry", "", "Registry flake URL or local path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: nixpm info <ecosystem>/<package>")
	}
	eco, name, err := parseEcoPkg(fs.Arg(0))
	if err != nil {
		return err
	}
	regRef, err := resolveSearchRegistry(*regFlag)
	if err != nil {
		return err
	}
	runner := nix.NewRunner(nil, nil)
	system, err := runner.CurrentSystem()
	if err != nil {
		return err
	}
	cat, err := runner.EvalCatalog(regRef, system)
	if err != nil {
		return err
	}
	entry, ok := cat[eco][name]
	if !ok {
		return fmt.Errorf("package %s/%s not found in registry %s", eco, name, regRef)
	}

	fmt.Printf("ID:           %s\n", entry.ID)
	fmt.Printf("Ecosystem:    %s\n", entry.Ecosystem)
	fmt.Printf("Name:         %s\n", entry.Name)
	fmt.Printf("Version:      %s\n", entry.Version)
	fmt.Printf("License:      %s\n", entry.License)
	fmt.Printf("Description:  %s\n", entry.Description)
	if entry.PackageName != "" {
		fmt.Printf("JS Import:    %s\n", entry.PackageName)
	}
	if entry.ImportPath != "" {
		fmt.Printf("Go Import:    %s\n", entry.ImportPath)
	}
	if entry.CrateName != "" {
		fmt.Printf("Rust Crate:   %s (type=%s, edition=%s)\n", entry.CrateName, entry.CrateType, entry.Edition)
	}
	if len(entry.Binaries) > 0 {
		fmt.Printf("Binaries:     %s\n", strings.Join(entry.Binaries, ", "))
	}
	if entry.PublishedAt > 0 {
		pubTime := time.Unix(entry.PublishedAt, 0).UTC()
		fmt.Printf("Published:    %s (%s ago)\n", pubTime.Format(time.RFC3339), formatHumanAge(time.Since(pubTime)))
	}
	if entry.Deprecated != "" {
		fmt.Printf("Deprecated:   %s\n", entry.Deprecated)
	}
	if len(entry.Insecure) > 0 {
		fmt.Printf("Advisories:   %s\n", strings.Join(entry.Insecure, "; "))
	}
	return nil
}

func cmdGraph(args []string) error {
	fs := flag.NewFlagSet("graph", flag.ContinueOnError)
	appFlag := fs.String("app", "", "Display dependency graph for specific monorepo app(s), comma-separated")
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
	lf, err := manifest.LoadLockfile(dir)
	if err != nil {
		return fmt.Errorf("loading %s (run 'nixpm install' first): %w", manifest.LockfileFilename, err)
	}

	hostSys, _ := nix.NewRunner(nil, nil).CurrentSystem()
	if hostSys == "" || !lf.HasSystem(hostSys) {
		hostSys = lf.DefaultSystem()
	}

	byID := make(map[string]manifest.LockedPackage)
	for _, p := range lf.Packages {
		byID[p.ID] = p
	}

	// Per-app graph view when [apps.*] is present
	if m.HasApps() && len(lf.Apps) > 0 {
		targetApps, _, err := resolveTargetApps(m, dir, *appFlag, false)
		if err != nil {
			return err
		}
		fmt.Printf("%s@%s (monorepo DAG — %s)\n", m.Project.Name, m.Project.Version, hostSys)
		for _, app := range targetApps {
			la, ok := lf.Apps[app.Name]
			if !ok {
				fmt.Printf("├── [app: %s] (not installed/locked yet)\n", app.Name)
				continue
			}
			fmt.Printf("├── [app: %s] (%s, dir=%s, %d pkgs)\n", app.Name, strings.Join(la.Ecosystems, ","), app.Dir, len(la.PackageIDs))
			for i, d := range la.Directs {
				branch := "├── "
				childPrefix := "│   │   "
				if i == len(la.Directs)-1 {
					branch = "└── "
					childPrefix = "│       "
				}
				p := byID[d.ID]
				aliasNote := ""
				if d.Alias != "" {
					aliasNote = fmt.Sprintf(" (as %s)", d.Alias)
				}
				fmt.Printf("│   %s%s%s%s -> %s\n", branch, p.ID, aliasNote, provenanceTag(p), shortStorePath(p.StorePathFor(hostSys)))
				printSubDeps(byID, p.Deps, childPrefix, hostSys)
			}
		}
		return nil
	}

	fmt.Printf("%s@%s (universal nixpm DAG — %s)\n", m.Project.Name, m.Project.Version, hostSys)
	for _, eco := range []string{"js", "go", "rust"} {
		var directs []manifest.LockedPackage
		for _, p := range lf.Packages {
			if p.Ecosystem == eco && p.Direct {
				directs = append(directs, p)
			}
		}
		if len(directs) == 0 {
			continue
		}
		fmt.Printf("├── [%s]\n", eco)
		for i, d := range directs {
			branch := "├── "
			childPrefix := "│   │   "
			if i == len(directs)-1 {
				branch = "└── "
				childPrefix = "│       "
			}
			aliasNote := ""
			if d.Alias != "" {
				aliasNote = fmt.Sprintf(" (as %s)", d.Alias)
			}
			provNote := provenanceTag(d)
			fmt.Printf("│   %s%s%s%s -> %s\n", branch, d.ID, aliasNote, provNote, shortStorePath(d.StorePathFor(hostSys)))
			printSubDeps(byID, d.Deps, childPrefix, hostSys)
		}
	}
	return nil
}

func provenanceTag(p manifest.LockedPackage) string {
	if p.Overridden {
		return fmt.Sprintf(" [override: %s]", p.Registry)
	}
	if strings.HasPrefix(p.Registry, "private:") {
		return fmt.Sprintf(" [%s]", p.Registry)
	}
	if p.Registry != "" && p.Registry != "default" {
		return fmt.Sprintf(" [registry: %s]", p.Registry)
	}
	return ""
}

func printSubDeps(byID map[string]manifest.LockedPackage, deps []string, prefix, system string) {
	for i, depID := range deps {
		branch := "├── "
		nextPrefix := prefix + "│   "
		if i == len(deps)-1 {
			branch = "└── "
			nextPrefix = prefix + "    "
		}
		p, ok := byID[depID]
		if !ok {
			fmt.Printf("%s%s\n", prefix+branch, depID)
			continue
		}
		fmt.Printf("%s%s%s -> %s\n", prefix+branch, p.ID, provenanceTag(p), shortStorePath(p.StorePathFor(system)))
		printSubDeps(byID, p.Deps, nextPrefix, system)
	}
}

func shortStorePath(sp string) string {
	const p = "/nix/store/"
	if !strings.HasPrefix(sp, p) {
		return sp
	}
	rest := strings.TrimPrefix(sp, p)
	if len(rest) > 42 {
		return "/nix/store/" + rest[:8] + "..." + rest[32:]
	}
	return sp
}
