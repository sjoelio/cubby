// cubby is a terminal database client for MySQL and Postgres.
package main

import (
	"fmt"
	"os"

	"cubby/internal/tui"
)

func main() {
	if err := tui.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "cubby:", err)
		os.Exit(1)
	}
}
