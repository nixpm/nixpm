package cli

import (
	"fmt"

	"nixpm.dev/nixpm/internal/manifest"
)

func cmdUpdate(args []string) error {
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

	if err := runInstall(dir, InstallOptions{}); err != nil {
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

	changes := 0
	for k, np := range newByID {
		op, existed := oldByID[k]
		if !existed {
			fmt.Printf("  + %s@%s\n", k, np.Version)
			changes++
		} else if op.StorePath != np.StorePath {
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
