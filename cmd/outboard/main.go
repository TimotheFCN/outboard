// Command outboard lets coding agents share a Mac. See README.md.
package main

import (
	"os"

	"outboard/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args))
}
