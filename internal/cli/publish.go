package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"nixpm.dev/nixpm/internal/nix"
)

func cmdPublish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	regDir := fs.String("registry", "", "Path to local checkout of nixpm-registry")
	eco := fs.String("eco", "", "Ecosystem: js | go | rust")
	name := fs.String("name", "", "Package name (e.g. my-lib)")
	version := fs.String("version", "0.1.0", "Package version (semver)")
	srcDir := fs.String("src", "", "Path to package source directory")
	desc := fs.String("desc", "", "Short package description")
	license := fs.String("license", "MIT", "SPDX license identifier")
	depsCSV := fs.String("deps", "", "Comma-separated registry dependency names")
	importPath := fs.String("import-path", "", "Go import path (default: nixpm.dev/<name>)")
	pkgName := fs.String("package-name", "", "JS package import name (default: <name>, supports @scope/name)")
	ts := fs.Bool("typescript", false, "JS package is written in TypeScript")
	crateType := fs.String("crate-type", "rlib", "Rust crate type: rlib | proc-macro")
	cacheURI := fs.String("cache", "", "Optional binary cache URI to push the verified artifact to")
	verify := fs.Bool("verify", true, "Hermetically build and validate nixpm.pkg/v1 ABI via Nix")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *regDir == "" || *eco == "" || *name == "" || *srcDir == "" {
		return fmt.Errorf("usage: nixpm publish --registry <dir> --eco <js|go|rust> --name <pkg> --version <ver> --src <dir>")
	}
	switch *eco {
	case "js", "go", "rust":
	default:
		return fmt.Errorf("unsupported ecosystem %q (expected js, go, or rust)", *eco)
	}
	if len(*name) < 2 {
		return fmt.Errorf("package name %q must be at least 2 characters for by-name sharding", *name)
	}

	absReg, err := filepath.Abs(*regDir)
	if err != nil {
		return err
	}
	absSrc, err := filepath.Abs(*srcDir)
	if err != nil {
		return err
	}

	prefix := strings.ToLower((*name)[:2])
	targetDir := filepath.Join(absReg, "packages", *eco, prefix, *name)
	targetSrc := filepath.Join(targetDir, "src")

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	_ = os.RemoveAll(targetSrc)
	if err := copyDir(absSrc, targetSrc); err != nil {
		return fmt.Errorf("copying source %s -> %s: %w", absSrc, targetSrc, err)
	}

	var deps []string
	if strings.TrimSpace(*depsCSV) != "" {
		for _, d := range strings.Split(*depsCSV, ",") {
			d = strings.TrimSpace(d)
			if d != "" {
				deps = append(deps, d)
			}
		}
	}

	pkgNix := renderPackageNix(*eco, *name, *version, *desc, *license, deps, *importPath, *pkgName, *ts, *crateType)
	pkgNixPath := filepath.Join(targetDir, "package.nix")
	if err := os.WriteFile(pkgNixPath, []byte(pkgNix), 0o644); err != nil {
		return err
	}
	fmt.Printf("Scaffolded %s\n", pkgNixPath)

	if *verify {
		runner := nix.NewRunner(nil, nil)
		system, err := runner.CurrentSystem()
		if err != nil {
			return err
		}
		installable := fmt.Sprintf("path:%s#packages.%s.\"%s/%s\"", absReg, system, *eco, *name)
		fmt.Printf("Verifying hermetic Nix build: %s...\n", installable)
		outPaths, err := runner.BuildInstallables([]string{installable})
		if err != nil {
			return fmt.Errorf("hermetic verification build failed: %w", err)
		}
		pm, err := nix.LoadPkgManifest(outPaths[0])
		if err != nil {
			return fmt.Errorf("ABI v1 verification failed: %w", err)
		}
		fmt.Printf("Verified ABI %s: %s -> %s (artifact=%s)\n", pm.Schema, pm.ID, pm.StorePath, pm.Artifacts.Lib)

		if *cacheURI != "" {
			uri := *cacheURI
			if !strings.Contains(uri, "://") {
				absCache, err := filepath.Abs(uri)
				if err != nil {
					return err
				}
				uri = "file://" + absCache
			}
			if err := runner.CopyToCache(uri, outPaths); err != nil {
				return fmt.Errorf("pushing to binary cache %s: %w", uri, err)
			}
			fmt.Printf("Pushed pre-compiled artifact to shared binary cache %s\n", uri)
		}
	}

	relPkg := filepath.Join("packages", *eco, prefix, *name)
	fmt.Printf("\nReady to publish PR to nixpm-registry:\n")
	fmt.Printf("  cd %s\n", absReg)
	fmt.Printf("  git checkout -b add-%s-%s\n", *eco, *name)
	fmt.Printf("  git add %s\n", relPkg)
	fmt.Printf("  git commit -m \"%s/%s: init at %s\"\n", *eco, *name, *version)
	return nil
}

func renderPackageNix(eco, name, version, desc, license string, deps []string, importPath, pkgName string, ts bool, crateType string) string {
	var b strings.Builder
	b.WriteString("{ mkPackage, ... }:\n")
	b.WriteString("mkPackage {\n")
	fmt.Fprintf(&b, "  pname = %q;\n", name)
	fmt.Fprintf(&b, "  version = %q;\n", version)
	fmt.Fprintf(&b, "  ecosystem = %q;\n", eco)
	b.WriteString("  src = ./src;\n")

	if len(deps) > 0 {
		b.WriteString("  deps = [\n")
		for _, d := range deps {
			fmt.Fprintf(&b, "    %q\n", d)
		}
		b.WriteString("  ];\n")
	}

	b.WriteString("\n  config = {\n")
	switch eco {
	case "js":
		pn := pkgName
		if pn == "" {
			pn = name
		}
		fmt.Fprintf(&b, "    packageName = %q;\n", pn)
		b.WriteString("    moduleType = \"module\";\n")
		if ts {
			b.WriteString("    typescript = true;\n")
			b.WriteString("    entry = \"index.js\";\n")
			b.WriteString("    types = \"index.d.ts\";\n")
		} else {
			b.WriteString("    entry = \"index.mjs\";\n")
		}
	case "go":
		ip := importPath
		if ip == "" {
			ip = "nixpm.dev/" + name
		}
		fmt.Fprintf(&b, "    importPath = %q;\n", ip)
		fmt.Fprintf(&b, "    packageName = %q;\n", strings.ReplaceAll(name, "-", ""))
	case "rust":
		fmt.Fprintf(&b, "    crateName = %q;\n", strings.ReplaceAll(name, "-", "_"))
		if crateType != "" && crateType != "rlib" {
			fmt.Fprintf(&b, "    crateType = %q;\n", crateType)
		}
		b.WriteString("    edition = \"2021\";\n")
		b.WriteString("    entry = \"lib.rs\";\n")
	}
	b.WriteString("  };\n\n")

	b.WriteString("  meta = {\n")
	fmt.Fprintf(&b, "    description = %q;\n", desc)
	fmt.Fprintf(&b, "    license = %q;\n", license)
	b.WriteString("  };\n")
	b.WriteString("}\n")
	return b.String()
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}
