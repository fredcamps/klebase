// Command klebase-bff serves the Klebase web UI and its bff.v1 API, and
// reaches the database only through pkg/client. It is built in M5.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "klebase-bff: not implemented yet (M5)")
	os.Exit(1)
}
