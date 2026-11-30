package greetd

import (
	"fmt"

	"nixpm.dev/strutil"
)

func FormatGreeting(target string) string {
	return fmt.Sprintf("Hello, %s!", strutil.Slugify(target))
}
