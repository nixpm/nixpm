package main

import (
	"fmt"
	"os"

	"nixpm.dev/logger"
)

func main() {
	out, err := logger.Event("Polyglot API", "info", "served from unified nixpm lockfile", map[string]any{"lang": "go"})
	if err != nil {
		os.Exit(1)
	}
	fmt.Println(out)
}
