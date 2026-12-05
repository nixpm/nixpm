//go:build unix

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// replaceProcessWithExec replaces the current nixpm process directly with `bin`
// via syscall.Exec() — zero lingering parent Go runtime, zero extra fork/wait!
func replaceProcessWithExec(workDir, bin string, argv, env []string) error {
	resolved := bin
	if !strings.Contains(bin, string(filepath.Separator)) {
		if p := lookPathInEnv(bin, env); p != "" {
			resolved = p
		} else if p, err := exec.LookPath(bin); err == nil {
			resolved = p
		}
	}
	if err := os.Chdir(workDir); err != nil {
		return err
	}
	return syscall.Exec(resolved, argv, env)
}

func lookPathInEnv(name string, env []string) string {
	pathVal := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			pathVal = strings.TrimPrefix(kv, "PATH=")
			break
		}
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, name)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
}
