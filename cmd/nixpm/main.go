package main

import (
	"os"

	"nixpm.dev/nixpm/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:]))
}
