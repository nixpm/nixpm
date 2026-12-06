package gocompile

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildStdlibImportCfg(t *testing.T, goBin, dst string) {
	t.Helper()
	cmd := exec.Command(goBin, "list", "-export", "-f", "{{if .Export}}packagefile {{.ImportPath}}={{.Export}}{{end}}", "fmt", "internal/abi", "runtime", "os", "io", "strconv", "errors", "sync", "syscall")
	// Use `go list -deps -export fmt` to get the full stdlib closure for fmt!
	cmd = exec.Command(goBin, "list", "-deps", "-export", "-f", "{{if .Export}}packagefile {{.ImportPath}}={{.Export}}{{end}}", "fmt")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off", "GOTELEMETRY=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps -export fmt failed: %v\n%s", err, string(out))
	}
	if err := os.WriteFile(dst, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunPrunesToEntryClosureAndCachesLocalPackages(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not in PATH")
	}

	tmp := t.TempDir()
	baseCfg := filepath.Join(tmp, "stdlib.importcfg")
	buildStdlibImportCfg(t, goBin, baseCfg)

	repo := filepath.Join(tmp, "mono")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/mono\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create 5 reachable library packages in a chain: pkg0 -> pkg1 -> ... -> pkg4
	for i := 0; i < 5; i++ {
		dir := filepath.Join(repo, "pkg", fmt.Sprintf("lib%d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		var src string
		if i == 0 {
			src = "package lib0\nfunc Val() int { return 10 }\n"
		} else {
			src = fmt.Sprintf("package lib%d\nimport \"example.com/mono/pkg/lib%d\"\nfunc Val() int { return lib%d.Val() + 1 }\n", i, i-1, i-1)
		}
		if err := os.WriteFile(filepath.Join(dir, "lib.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Create 150 UNRELATED packages (including one with a syntax/missing-import error!)
	// to prove BFS pruning NEVER visits or compiles them!
	for i := 0; i < 150; i++ {
		dir := filepath.Join(repo, "pkg", fmt.Sprintf("unused%03d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		src := fmt.Sprintf("package unused%03d\nimport _ \"nonexistent.example.com/should/never/be/compiled\"\nfunc X() {}\n", i)
		if err := os.WriteFile(filepath.Join(dir, "unused.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Main target ./app/svc imports only lib4
	svcDir := filepath.Join(repo, "app", "svc")
	if err := os.MkdirAll(svcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mainFile := filepath.Join(svcDir, "main.go")
	if err := os.WriteFile(mainFile, []byte(`package main
import (
	"fmt"
	"example.com/mono/pkg/lib4"
)
func main() { fmt.Printf("v1=%d\n", lib4.Val()) }
`), 0o644); err != nil {
		t.Fatal(err)
	}

	outBin := filepath.Join(tmp, "out", "svc")
	outLib := filepath.Join(tmp, "obj")
	cacheDir := filepath.Join(tmp, "pkg-cache")
	linkStamp := filepath.Join(tmp, "stamps", "svc.hash")

	// 1. Cold build: discovers ONLY 6 packages (5 libs + main), ignores all 150 unused packages!
	var st1 Stats
	n1, err := Run(Options{
		GoBin:         goBin,
		Module:        "example.com/mono",
		SrcDir:        repo,
		OutLibDir:     outLib,
		BaseImportCfg: baseCfg,
		LinkMain:      "./app/svc",
		LinkOut:       outBin,
		CacheDir:      cacheDir,
		LinkStampPath: linkStamp,
		Stats:         &st1,
	})
	if err != nil {
		t.Fatalf("cold Run failed: %v", err)
	}
	if st1.Discovered != 6 || n1 != 6 || st1.Compiled != 6 || st1.Cached != 0 || st1.LinkSkipped {
		t.Fatalf("unexpected cold stats: n=%d stats=%+v", n1, st1)
	}
	out1, err := exec.Command(outBin).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out1)) != "v1=14" {
		t.Fatalf("unexpected binary output: %q (%v)", string(out1), err)
	}

	// 2. Warm no-op build (even after editing an UNRELATED package!): 0 compiled, 6 cached, LinkSkipped=true!
	if err := os.WriteFile(filepath.Join(repo, "pkg", "unused042", "unused.go"), []byte("package unused042\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var st2 Stats
	if _, err := Run(Options{
		GoBin:         goBin,
		Module:        "example.com/mono",
		SrcDir:        repo,
		OutLibDir:     outLib,
		BaseImportCfg: baseCfg,
		LinkMain:      "./app/svc",
		LinkOut:       outBin,
		CacheDir:      cacheDir,
		LinkStampPath: linkStamp,
		Stats:         &st2,
	}); err != nil {
		t.Fatalf("warm Run failed: %v", err)
	}
	if st2.Compiled != 0 || st2.Cached != 6 || !st2.LinkSkipped {
		t.Fatalf("expected 100%% cached no-op build, got %+v", st2)
	}

	// 3. 1-line leaf edit in main.go: ONLY 1 package compiled (main), 5 library packages cached!
	if err := os.WriteFile(mainFile, []byte(`package main
import (
	"fmt"
	"example.com/mono/pkg/lib4"
)
func main() { fmt.Printf("v2=%d\n", lib4.Val()) }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var st3 Stats
	if _, err := Run(Options{
		GoBin:         goBin,
		Module:        "example.com/mono",
		SrcDir:        repo,
		OutLibDir:     outLib,
		BaseImportCfg: baseCfg,
		LinkMain:      "./app/svc",
		LinkOut:       outBin,
		CacheDir:      cacheDir,
		LinkStampPath: linkStamp,
		Stats:         &st3,
	}); err != nil {
		t.Fatalf("leaf-edit Run failed: %v", err)
	}
	if st3.Compiled != 1 || st3.Cached != 5 || st3.LinkSkipped {
		t.Fatalf("expected 1 compiled + 5 cached + relinked on leaf edit, got %+v", st3)
	}
	out3, err := exec.Command(outBin).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out3)) != "v2=14" {
		t.Fatalf("unexpected leaf-edit output: %q (%v)", string(out3), err)
	}
}
