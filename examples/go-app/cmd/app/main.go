package main

import (
	"fmt"
	"os"

	"nixpm.dev/greetd"
	"nixpm.dev/logger"
)

func main() {
	fmt.Println(greetd.FormatGreeting("Go Without GOPROXY"))
	rec, err := logger.Event("Billing Service", "info", "compiled from pre-built nix .a archives", map[string]any{
		"zeroGoGet": true,
		"latencyMs": 12,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(rec)
}
