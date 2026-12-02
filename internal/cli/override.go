package cli

import (
	"flag"
	"fmt"
	"sort"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
)

func cmdRegistry(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: nixpm registry <list|add|remove|check|fmt|affected|audit-security|update> ...")
	}
	switch args[0] {
	case "check":
		return cmdRegistryCheck(args[1:])
	case "fmt", "format":
		return cmdRegistryFmt(args[1:])
	case "affected":
		return cmdRegistryAffected(args[1:])
	case "audit-security", "audit":
		return cmdRegistryAuditSecurity(args[1:])
	case "update":
		return cmdRegistryUpdate(args[1:])
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}

	switch args[0] {
	case "list", "ls":
		regs := m.AllRegistries()
		names := make([]string, 0, len(regs))
		for k := range regs {
			names = append(names, k)
		}
		sort.Slice(names, func(i, j int) bool {
			if names[i] == "default" {
				return true
			}
			if names[j] == "default" {
				return false
			}
			return names[i] < names[j]
		})
		for _, name := range names {
			fmt.Printf("%-14s %s\n", name, regs[name])
		}
		return nil

	case "add", "set":
		if len(args) != 3 {
			return fmt.Errorf("usage: nixpm registry add <name> <url>")
		}
		name, url := args[1], args[2]
		m.SetRegistry(name, url)
		if err := m.Save(dir); err != nil {
			return err
		}
		fmt.Printf("Pinned registry %q = %s in %s\n", name, url, manifest.ManifestFilename)
		return nil

	case "remove", "rm":
		if len(args) != 2 {
			return fmt.Errorf("usage: nixpm registry remove <name>")
		}
		if !m.RemoveRegistry(args[1]) {
			return fmt.Errorf("cannot remove registry %q (not found or is 'default')", args[1])
		}
		if err := m.Save(dir); err != nil {
			return err
		}
		fmt.Printf("Removed registry %q from %s\n", args[1], manifest.ManifestFilename)
		return nil

	default:
		return fmt.Errorf("unknown registry subcommand %q (expected list, add, or remove)", args[0])
	}
}

func cmdOverride(args []string) error {
	fs := flag.NewFlagSet("override", flag.ContinueOnError)
	regName := fs.String("registry", "", "Named registry pin from [registries] (e.g. hotfix)")
	srcPkg := fs.String("pkg", "", "Package name inside the secondary registry (defaults to target name)")
	localPath := fs.String("path", "", "Local patch directory (containing package.nix) or .nix file")
	featuresCSV := fs.String("features", "", "Comma-separated Rust crate features to enable (e.g. alloc,std,unicode)")
	remove := fs.Bool("remove", false, "Remove an existing override")
	list := fs.Bool("list", false, "List active overrides")
	noInstall := fs.Bool("no-install", false, "Update nixpm.toml without running install")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"remove": true, "list": true, "no-install": true})); err != nil {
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

	if *list {
		count := 0
		for _, eco := range []string{"js", "go", "rust"} {
			for _, ov := range m.Overrides[eco] {
				var parts []string
				if ov.Path != "" {
					parts = append(parts, "path:"+ov.Path)
				} else if ov.Registry != "" {
					s := "registry:" + ov.Registry
					if ov.Package != "" && ov.Package != ov.Target {
						s += "/" + ov.Package
					}
					parts = append(parts, s)
				}
				if len(ov.Features) > 0 {
					parts = append(parts, "features=["+strings.Join(ov.Features, ",")+"]")
				}
				fmt.Printf("  %s/%-20s -> %s\n", eco, ov.Target, strings.Join(parts, " "))
				count++
			}
		}
		if count == 0 {
			fmt.Println("No active surgical overrides.")
		}
		return nil
	}

	if fs.NArg() != 1 {
		return fmt.Errorf("usage: nixpm override <eco>/<pkg> (--registry <name> [--pkg <src>] | --path <dir> | --features f1,f2 | --remove)")
	}
	eco, target, err := parseEcoPkg(fs.Arg(0))
	if err != nil {
		return err
	}

	if *remove {
		if !m.RemoveOverride(eco, target) {
			return fmt.Errorf("override %s/%s not found in %s", eco, target, manifest.ManifestFilename)
		}
		if err := m.Save(dir); err != nil {
			return err
		}
		fmt.Printf("Removed override %s/%s from %s\n", eco, target, manifest.ManifestFilename)
		if *noInstall {
			return nil
		}
		return runInstall(dir, InstallOptions{})
	}

	features := splitCSV(*featuresCSV)
	if *regName == "" && *localPath == "" && len(features) == 0 {
		return fmt.Errorf("specify --registry <name>, --path <dir>, or --features f1,f2 (or --remove)")
	}
	if *regName != "" && *localPath != "" {
		return fmt.Errorf("cannot specify both --registry and --path")
	}
	if *localPath != "" && len(features) > 0 {
		return fmt.Errorf("cannot combine --path and --features (set features in package.nix)")
	}

	pkg := *srcPkg
	if pkg == "" && *regName != "" {
		pkg = target
	}
	m.SetOverride(eco, manifest.OverrideSpec{
		Target:   target,
		Registry: *regName,
		Package:  pkg,
		Path:     *localPath,
		Features: features,
	})
	if err := m.Save(dir); err != nil {
		return err
	}

	if *localPath != "" {
		fmt.Printf("Added surgical override %s/%s -> path:%s\n", eco, target, *localPath)
	} else if len(features) > 0 && *regName == "" {
		fmt.Printf("Added surgical feature override %s/%s -> features=[%s]\n", eco, target, strings.Join(features, ", "))
	} else {
		fmt.Printf("Added surgical override %s/%s -> registry:%s (%s)\n", eco, target, *regName, pkg)
	}
	if *noInstall {
		return nil
	}
	return runInstall(dir, InstallOptions{})
}
