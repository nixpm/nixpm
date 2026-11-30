package cli

import (
	"flag"
	"fmt"

	"nixpm.dev/nixpm/internal/manifest"
)

func cmdAdd(args []string) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	alias := fs.String("as", "", "Optional local import/crate alias")
	noInstall := fs.Bool("no-install", false, "Update nixpm.toml without running install")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: nixpm add <ecosystem>/<package> [--as <alias>]")
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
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
		m.AddDep(eco, key, pkg, *alias)
		fmt.Printf("Added %s/%s to %s\n", eco, pkg, manifest.ManifestFilename)
	}

	if err := m.Save(dir); err != nil {
		return err
	}
	if *noInstall {
		return nil
	}
	return runInstall(dir, InstallOptions{})
}

func cmdRemove(args []string) error {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	noInstall := fs.Bool("no-install", false, "Update nixpm.toml without re-syncing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: nixpm remove <ecosystem>/<package>")
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}

	for _, spec := range fs.Args() {
		eco, pkg, err := parseEcoPkg(spec)
		if err != nil {
			return err
		}
		if !m.RemoveDep(eco, pkg) {
			return fmt.Errorf("%s/%s not found in %s", eco, pkg, manifest.ManifestFilename)
		}
		fmt.Printf("Removed %s/%s from %s\n", eco, pkg, manifest.ManifestFilename)
	}

	if err := m.Save(dir); err != nil {
		return err
	}
	if *noInstall {
		return nil
	}
	return runInstall(dir, InstallOptions{})
}
