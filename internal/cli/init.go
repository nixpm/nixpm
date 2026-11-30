package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"nixpm.dev/nixpm/internal/manifest"
)

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	name := fs.String("name", "", "Project name (defaults to current directory name)")
	registry := fs.String("registry", "", "Registry flake URL or local path (e.g. path:./registry)")
	lang := fs.String("lang", "", "Optional target language scaffold: js | go | rust | polyglot")
	force := fs.Bool("force", false, "Overwrite existing nixpm.toml")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	target := filepath.Join(cwd, manifest.ManifestFilename)
	if !*force {
		if _, err := os.Stat(target); err == nil {
			return fmt.Errorf("%s already exists (use --force to overwrite)", target)
		}
	}

	projName := *name
	if projName == "" {
		projName = filepath.Base(cwd)
	}
	regURL := *registry
	if regURL == "" {
		// Auto-detect local ./registry if present in cwd or ancestor
		regURL = detectLocalRegistry(cwd)
	}

	m := manifest.NewDefault(projName, regURL)
	switch *lang {
	case "js":
		m.Build.JS = manifest.JSBuildConfig{Entry: "src/index.mjs"}
	case "go":
		m.Build.Go = manifest.GoBuildConfig{Module: "example.com/" + projName, Entry: "cmd/app", Output: "bin/" + projName}
	case "rust":
		m.Build.Rust = manifest.RustBuildConfig{Entry: "src/main.rs", Edition: "2021", Output: "bin/" + projName}
	case "polyglot":
		m.Build.JS = manifest.JSBuildConfig{Entry: "js/index.mjs"}
		m.Build.Go = manifest.GoBuildConfig{Module: "example.com/" + projName, Entry: "go/cmd/app", Output: "bin/" + projName + "-go"}
		m.Build.Rust = manifest.RustBuildConfig{Entry: "rust/src/main.rs", Edition: "2021", Output: "bin/" + projName + "-rs"}
	}

	if err := m.Save(cwd); err != nil {
		return err
	}
	fmt.Printf("Created %s (project=%s, registry=%s)\n", manifest.ManifestFilename, projName, regURL)
	return nil
}

func detectLocalRegistry(cwd string) string {
	dir := cwd
	for {
		cand := filepath.Join(dir, "registry", "flake.nix")
		if _, err := os.Stat(cand); err == nil {
			rel, err := filepath.Rel(cwd, filepath.Join(dir, "registry"))
			if err == nil {
				return "path:" + rel
			}
			return "path:" + filepath.Join(dir, "registry")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "github:nixpm/registry"
}
