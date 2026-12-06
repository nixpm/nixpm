package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestComputeGoClosuresAndCheck(t *testing.T) {
	tmp := t.TempDir()
	write := func(rel, content string) {
		full := filepath.Join(tmp, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("go.mod", "module example.com/mono\n\ngo 1.24\n")
	write("internal/log/log.go", "package log\nfunc Msg() string { return \"ok\" }\n")
	write("internal/auth/auth.go", `package auth
import (
	_ "embed"
	"example.com/mono/internal/log"
)
//go:embed templates/*
var Tpl string
func Check() string { return log.Msg() + Tpl }
`)
	// Embed asset subdir that ALSO contains a *_test.go file!
	write("internal/auth/templates/welcome.txt", "hello-embed")
	write("internal/auth/templates/dummy_test.go", "package templates\n")
	write("internal/unrelated/other.go", "package unrelated\n")
	write("cmd/svc-a/main.go", `package main
import (
	"fmt"
	"example.com/mono/internal/auth"
)
func main() { fmt.Println(auth.Check()) }
`)
	write("cmd/svc-b/main.go", `package main
import (
	"fmt"
	"example.com/mono/internal/log"
)
func main() { fmt.Println(log.Msg()) }
`)

	graph, err := ComputeGoClosures(tmp, "", nil, nil, false)
	if err != nil {
		t.Fatalf("ComputeGoClosures failed: %v", err)
	}
	wantA := []string{"cmd/svc-a", "internal/auth", "internal/log"}
	wantB := []string{"cmd/svc-b", "internal/log"}
	if !reflect.DeepEqual(graph.Targets["cmd/svc-a"], wantA) {
		t.Fatalf("cmd/svc-a closure = %v, want %v", graph.Targets["cmd/svc-a"], wantA)
	}
	if !reflect.DeepEqual(graph.Targets["cmd/svc-b"], wantB) {
		t.Fatalf("cmd/svc-b closure = %v, want %v", graph.Targets["cmd/svc-b"], wantB)
	}
	wantEmbed := []string{"internal/auth/templates"}
	if !reflect.DeepEqual(graph.EmbedDirs["internal/auth"], wantEmbed) {
		t.Fatalf("embedDirs[internal/auth] = %v, want %v", graph.EmbedDirs["internal/auth"], wantEmbed)
	}

	// Verify CLI write + --check pass + drift detection
	outFile := filepath.Join(tmp, "local-closures.json")
	if err := cmdGoClosures([]string{"-src", tmp, "-out", outFile}); err != nil {
		t.Fatalf("cmdGoClosures write failed: %v", err)
	}
	if err := cmdGoClosures([]string{"-src", tmp, "-out", outFile, "--check"}); err != nil {
		t.Fatalf("cmdGoClosures --check failed: %v", err)
	}
	// Mutate file -> --check must fail!
	_ = os.WriteFile(outFile, []byte("{}\n"), 0o644)
	if err := cmdGoClosures([]string{"-src", tmp, "-out", outFile, "--check"}); err == nil {
		t.Fatalf("expected --check to fail on stale closures file")
	}
}
