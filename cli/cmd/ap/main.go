// Command ap is the agent-platform command-line tool.
package main

import (
	"os"

	"agent-platform/cli/internal/ap"
)

func main() {
	os.Exit(ap.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}
