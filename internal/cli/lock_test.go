package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"nixpm.dev/nixpm/internal/manifest"
)

func TestPinFlakeRefToRev(t *testing.T) {
	rev := "67a77f5fbc7b105d4805fd1916ead30a058ec868"
	cases := []struct {
		in   string
		want string
	}{
		{"github:nixpm/registry", "github:nixpm/registry/" + rev},
		{"github:nixpm/registry/main", "github:nixpm/registry/" + rev},
		{"github:nixpm/registry/release-26.11?dir=sub", "github:nixpm/registry/" + rev + "?dir=sub"},
		{"github:nixpm/registry?ref=main", "github:nixpm/registry/" + rev},
		{"gitlab:acme/reg/dev", "gitlab:acme/reg/" + rev},
		{"git+https://example.com/reg.git?ref=main", "git+https://example.com/reg.git?rev=" + rev},
	}
	for _, tc := range cases {
		got, err := pinFlakeRefToRev(tc.in, rev)
		if err != nil {
			t.Errorf("pinFlakeRefToRev(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("pinFlakeRefToRev(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := pinFlakeRefToRev("path:/tmp/reg", rev); err == nil {
		t.Errorf("expected error pinning git rev on path: registry")
	}
}

func TestFlakeLockSyncAndCheck(t *testing.T) {
	tmp := t.TempDir()
	revA := "1111111111111111111111111111111111111111"
	revB := "2222222222222222222222222222222222222222"

	flakeLock := filepath.Join(tmp, "flake.lock")
	flakeLockJSON := `{
  "nodes": {
    "nixpm-registry": {
      "locked": {
        "owner": "nixpm",
        "repo": "registry",
        "rev": "` + revA + `",
        "type": "github"
      }
    },
    "custom-reg": {
      "locked": {
        "owner": "acme",
        "repo": "private-registry",
        "rev": "` + revB + `",
        "type": "github"
      }
    },
    "root": {
      "inputs": {
        "nixpm-registry": "nixpm-registry",
        "private": "custom-reg"
      }
    }
  },
  "root": "root",
  "version": 7
}`
	if err := os.WriteFile(flakeLock, []byte(flakeLockJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// Auto-detect nixpm-registry
	inName, locked, err := resolveRegistryFromFlakeLock(flakeLock, "")
	if err != nil {
		t.Fatalf("resolveRegistryFromFlakeLock auto-detect failed: %v", err)
	}
	if inName != "nixpm-registry" || locked.Rev != revA {
		t.Fatalf("got (%q, %q), want (nixpm-registry, %s)", inName, locked.Rev, revA)
	}

	// Explicit --flake-input
	inName, locked, err = resolveRegistryFromFlakeLock(flakeLock, "private")
	if err != nil {
		t.Fatalf("resolveRegistryFromFlakeLock explicit failed: %v", err)
	}
	if inName != "private" || locked.Rev != revB {
		t.Fatalf("got (%q, %q), want (private, %s)", inName, locked.Rev, revB)
	}

	// Matching nixpm.lock passes check
	lf := &manifest.Lockfile{
		Schema: manifest.LockfileSchema,
		Registry: manifest.LockedRegistry{
			URL: "github:nixpm/registry",
			Rev: revA,
		},
		Registries: map[string]manifest.LockedRegistry{
			"default": {URL: "github:nixpm/registry", Rev: revA},
		},
	}
	if err := lf.Save(tmp); err != nil {
		t.Fatal(err)
	}
	if err := checkLockAgainstFlakeLock(tmp, flakeLock, "", "default"); err != nil {
		t.Fatalf("expected matching lock check to succeed, got: %v", err)
	}

	// Drifted nixpm.lock fails with actionable message
	lf.Registry.Rev = revB
	lf.Registries["default"] = manifest.LockedRegistry{URL: "github:nixpm/registry", Rev: revB}
	if err := lf.Save(tmp); err != nil {
		t.Fatal(err)
	}
	err = checkLockAgainstFlakeLock(tmp, flakeLock, "", "default")
	if err == nil {
		t.Fatalf("expected drift check to fail")
	}
	if !strings.Contains(err.Error(), "nixpm lock --sync-flake") {
		t.Fatalf("expected actionable sync hint in error, got: %v", err)
	}
}

func TestCmdGoVendorLockfileAndPaths(t *testing.T) {
	tmp := t.TempDir()
	srcPkg := filepath.Join(tmp, "pkg-src")
	outPkg := filepath.Join(tmp, "pkg-out")
	if err := os.MkdirAll(srcPkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(outPkg, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(srcPkg, "foo.go"), []byte("package foo\n"), 0o644)
	_ = os.WriteFile(filepath.Join(outPkg, "lib", "importcfg"), []byte("packagefile example.com/foo=/nix/store/x/lib/foo.a\n"), 0o644)

	lf := &manifest.Lockfile{
		Schema: manifest.LockfileSchema,
		Packages: []manifest.LockedPackage{
			{
				ID:        "go/example.com/foo@v1.2.3",
				Ecosystem: "go",
				Name:      "example.com/foo",
				Version:   "v1.2.3",
			},
		},
	}
	if err := lf.Save(tmp); err != nil {
		t.Fatal(err)
	}

	pathsFile := filepath.Join(tmp, "paths.json")
	pathsBytes, _ := json.Marshal(map[string]vendorPathEntry{
		"example.com/foo": {Out: outPkg, Source: srcPkg},
	})
	_ = os.WriteFile(pathsFile, pathsBytes, 0o644)

	outVendor := filepath.Join(tmp, "vendor-out")
	if err := cmdGoVendor([]string{
		"-out", outVendor,
		"-lockfile", filepath.Join(tmp, manifest.LockfileFilename),
		"-paths", pathsFile,
		"-module", "example.com/app",
		"-go-version", "1.26",
	}); err != nil {
		t.Fatalf("cmdGoVendor failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outVendor, "vendor", "example.com", "foo", "foo.go")); err != nil {
		t.Fatalf("expected vendored foo.go: %v", err)
	}
	modBytes, err := os.ReadFile(filepath.Join(outVendor, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(modBytes), "example.com/foo v1.2.3") {
		t.Fatalf("expected example.com/foo v1.2.3 in synthetic go.mod:\n%s", string(modBytes))
	}
}

func TestCmdGoTestStandaloneWithSkip(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not in PATH")
	}

	tmp := t.TempDir()
	// Build a minimal stdlib importcfg from the local Go toolchain using `go list -deps -export`
	cmdDeps := exec.Command(goBin, "list", "-deps", "-export", "-f", "{{if .Export}}packagefile {{.ImportPath}}={{.Export}}{{end}}", "testing", "testing/internal/testdeps", "fmt", "strings", "os")
	cmdDeps.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off", "GOCACHE="+filepath.Join(tmp, "gocache"))
	out, err := cmdDeps.Output()
	if err != nil || len(out) == 0 {
		t.Fatalf("could not build stdlib importcfg: %v", err)
	}
	cfgPath := filepath.Join(tmp, "stdlib.importcfg")
	if err := os.WriteFile(cfgPath, out, 0o644); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(tmp, "mod")
	_ = os.MkdirAll(filepath.Join(srcDir, "pkg", "mathutil"), 0o755)
	_ = os.MkdirAll(filepath.Join(srcDir, "pkg", "app"), 0o755)
	_ = os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/standalonetest\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(srcDir, "pkg", "mathutil", "add.go"), []byte("package mathutil\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(srcDir, "pkg", "app", "app_test.go"), []byte(`package app

import (
	"testing"
	"example.com/standalonetest/pkg/mathutil"
)

func TestAdd(t *testing.T) {
	if got := mathutil.Add(2, 3); got != 5 {
		t.Fatalf("got %d, want 5", got)
	}
}

func TestSkipped(t *testing.T) {
	t.Fatal("should have been skipped by -skip")
}
`), 0o644)

	if err := cmdGoTest([]string{
		"-go", goBin,
		"-importcfg", cfgPath,
		"-src", srcDir,
		"-skip", "TestSkipped",
		"-count", "1",
		"-timeout", "30s",
		"./pkg/app",
	}); err != nil {
		t.Fatalf("cmdGoTest failed: %v", err)
	}
}

func TestCmdGoTestPackageMainAndExternalTestDiamond(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not in PATH")
	}

	tmp := t.TempDir()
	cmdDeps := exec.Command(goBin, "list", "-deps", "-export", "-f", "{{if .Export}}packagefile {{.ImportPath}}={{.Export}}{{end}}", "testing", "testing/internal/testdeps", "fmt", "strings", "os")
	cmdDeps.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off", "GOCACHE="+filepath.Join(tmp, "gocache"))
	out, err := cmdDeps.Output()
	if err != nil || len(out) == 0 {
		t.Fatalf("could not build stdlib importcfg: %v", err)
	}
	cfgPath := filepath.Join(tmp, "stdlib.importcfg")
	if err := os.WriteFile(cfgPath, out, 0o644); err != nil {
		t.Fatal(err)
	}

	srcDir := filepath.Join(tmp, "mod")
	write := func(rel, content string) {
		full := filepath.Join(srcDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("go.mod", "module example.com/gotestfixes\n\ngo 1.24\n")

	// Bug 1 repro: `package main` where main_test.go directly invokes `main()`
	// (previously caused BOTH init cycle with var _nixpmTests AND infinite recursion into test-runner main()!).
	write("cmd/cli/main.go", `package main

var runCount int
var entry = main

func main() {
	runCount++
}
`)
	write("cmd/cli/main_test.go", `package main

import "testing"

func TestInvokeMainDirectly(t *testing.T) {
	runCount = 0
	main()
	entry()
	if runCount != 2 {
		t.Fatalf("expected runCount=2, got %d", runCount)
	}
}
`)

	// Bug 2 repro: `package foo` has BOTH internal foo_test.go (export_test.go / internal test)
	// AND external `package foo_test` importing `foo/sub` which itself imports `foo`!
	// Previously failed `go tool link` with export-data fingerprint mismatch for `foo`!
	write("pkg/foo/foo.go", `package foo

func Base() string { return "base" }
`)
	write("pkg/foo/foo_test.go", `package foo

import "testing"

var ExportedForTest = "internal-helper"

func TestInternalFoo(t *testing.T) {
	if Base() != "base" {
		t.Fatalf("unexpected Base()")
	}
}
`)
	write("pkg/foo/sub/sub.go", `package sub

import "example.com/gotestfixes/pkg/foo"

func Wrapped() string { return "sub:" + foo.Base() }
`)
	write("pkg/foo/ext_test.go", `package foo_test

import (
	"testing"
	"example.com/gotestfixes/pkg/foo"
	"example.com/gotestfixes/pkg/foo/sub"
)

func TestExternalDiamond(t *testing.T) {
	if got := sub.Wrapped() + ":" + foo.ExportedForTest; got != "sub:base:internal-helper" {
		t.Fatalf("got %q", got)
	}
}
`)

	if err := cmdGoTest([]string{
		"-go", goBin,
		"-importcfg", cfgPath,
		"-src", srcDir,
		"-v",
		"./...",
	}); err != nil {
		t.Fatalf("cmdGoTest failed on package main / external diamond repro: %v", err)
	}
}
