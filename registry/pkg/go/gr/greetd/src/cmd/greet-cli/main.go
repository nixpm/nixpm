package main

import (
	"fmt"
	"os"
	"strings"

	"nixpm.dev/greetd"
)

func main() {
	name := "nixpm world"
	if len(os.Args) > 1 {
		name = strings.Join(os.Args[1:], " ")
	}
	fmt.Println(greetd.FormatGreeting(name))
}
