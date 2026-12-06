package cli

import (
	"flag"
	"fmt"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	minAge := fs.String("min-age", "", "Override minimum release age policy (default 5d; e.g. 0, 7d, 48h)")
	ignoreMinAge := fs.Bool("ignore-min-age", false, "Bypass minimum release age cooldown (e.g. for urgent CVE hotfixes)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"ignore-min-age": true})); err != nil {
		return err
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}

	oldLock, _ := manifest.LoadLockfile(dir)
	oldByID := make(map[string]manifest.LockedPackage)
	if oldLock != nil {
		for _, p := range oldLock.Packages {
			oldByID[p.Ecosystem+"/"+p.Name] = p
		}
	}

	if err := runInstall(dir, InstallOptions{
		MinAge:       *minAge,
		IgnoreMinAge: *ignoreMinAge,
	}); err != nil {
		return err
	}

	newLock, err := manifest.LoadLockfile(dir)
	if err != nil {
		return err
	}

	newByID := make(map[string]manifest.LockedPackage)
	for _, p := range newLock.Packages {
		newByID[p.Ecosystem+"/"+p.Name] = p
	}

	hostSys := newLock.DefaultSystem()
	if s, err := nix.NewRunner(nil, nil).CurrentSystem(); err == nil && newLock.HasSystem(s) {
		hostSys = s
	}

	changes := 0
	for k, np := range newByID {
		op, existed := oldByID[k]
		if !existed {
			fmt.Printf("  + %s@%s\n", k, np.Version)
			changes++
		} else if op.StorePathFor(hostSys) != np.StorePathFor(hostSys) {
			fmt.Printf("  ~ %s: %s -> %s\n", k, op.Version, np.Version)
			changes++
		}
	}
	for k, op := range oldByID {
		if _, exists := newByID[k]; !exists {
			fmt.Printf("  - %s@%s\n", k, op.Version)
			changes++
		}
	}
	if changes == 0 {
		fmt.Println("All packages are already up to date with the registry snapshot.")
	}
	return nil
}
