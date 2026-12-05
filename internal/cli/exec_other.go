//go:build !unix

package cli

import (
	"os"
	"os/exec"
)

func replaceProcessWithExec(workDir, bin string, argv, env []string) error {
	cmd := exec.Command(bin, argv[1:]...)
	cmd.Dir = workDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Env = env
	return cmd.Run()
}
