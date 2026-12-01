// Command outboard turns a spare Mac into a shared build and test host for
// coding agents working from Linux. See README.md.
package main

import (
	"os"

	"outboard/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:]))
}
