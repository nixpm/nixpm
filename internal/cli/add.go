package cli

import (
	"flag"
	"fmt"

	"nixpm.dev/nixpm/internal/manifest"
)

func cmdAdd(args []string) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	alias := fs.String("as", "", "Optional local import/crate alias")
	regName := fs.String("registry", "", "Optional named registry pin from [registries]")
	appFlag := fs.String("app", "", "Target monorepo app under [apps.<name>] (auto-detected from cwd)")
	noInstall := fs.Bool("no-install", false, "Update nixpm.toml without running install")
	minAge := fs.String("min-age", "", "Override minimum release age policy (default 5d; e.g. 0, 7d, 48h)")
	ignoreMinAge := fs.Bool("ignore-min-age", false, "Bypass minimum release age cooldown (e.g. for urgent CVE hotfixes)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"no-install": true, "ignore-min-age": true})); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: nixpm add <ecosystem>/<package> [--app <name>] [--registry <name>] [--as <alias>]")
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}

	targetApp, err := resolveSingleApp(m, dir, *appFlag, false)
	if err != nil {
		return err
	}

	for _, spec := range fs.Args() {
		eco, pkg, err := parseEcoPkg(spec)
		if err != nil {
			return err
		}
		key := pkg
		if *alias != "" && fs.NArg() == 1 {
			key = *alias
		}
		if targetApp != nil {
			if err := m.AddAppDepWithRegistry(targetApp.Name, eco, key, pkg, *alias, *regName); err != nil {
				return err
			}
			fmt.Printf("Added %s/%s to [apps.%s.deps.%s] in %s\n", eco, pkg, targetApp.Name, eco, manifest.ManifestFilename)
		} else {
			m.AddDepWithRegistry(eco, key, pkg, *alias, *regName)
			if *regName != "" {
				fmt.Printf("Added %s/%s (registry=%s) to %s\n", eco, pkg, *regName, manifest.ManifestFilename)
			} else {
				fmt.Printf("Added %s/%s to %s\n", eco, pkg, manifest.ManifestFilename)
			}
		}
	}

	if err := m.Save(dir); err != nil {
		return err
	}
	if *noInstall {
		return nil
	}
	addOpts := InstallOptions{
		MinAge:       *minAge,
		IgnoreMinAge: *ignoreMinAge,
	}
	if targetApp != nil {
		addOpts.App = targetApp.Name
	}
	return runInstall(dir, addOpts)
}

func cmdRemove(args []string) error {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	appFlag := fs.String("app", "", "Target monorepo app under [apps.<name>] (auto-detected from cwd)")
	noInstall := fs.Bool("no-install", false, "Update nixpm.toml without re-syncing")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"no-install": true})); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: nixpm remove <ecosystem>/<package> [--app <name>]")
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}

	targetApp, err := resolveSingleApp(m, dir, *appFlag, false)
	if err != nil {
		return err
	}

	for _, spec := range fs.Args() {
		eco, pkg, err := parseEcoPkg(spec)
		if err != nil {
			return err
		}
		if targetApp != nil {
			ok, err := m.RemoveAppDep(targetApp.Name, eco, pkg)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%s/%s not found in [apps.%s.deps.%s]", eco, pkg, targetApp.Name, eco)
			}
			fmt.Printf("Removed %s/%s from [apps.%s.deps.%s]\n", eco, pkg, targetApp.Name, eco)
		} else {
			if !m.RemoveDep(eco, pkg) {
				return fmt.Errorf("%s/%s not found in %s", eco, pkg, manifest.ManifestFilename)
			}
			fmt.Printf("Removed %s/%s from %s\n", eco, pkg, manifest.ManifestFilename)
		}
	}

	if err := m.Save(dir); err != nil {
		return err
	}
	if *noInstall {
		return nil
	}
	rmOpts := InstallOptions{}
	if targetApp != nil {
		rmOpts.App = targetApp.Name
	}
	return runInstall(dir, rmOpts)
}
