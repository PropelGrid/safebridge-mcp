// Command safebridge compiles REST and SOAP specs into a stateless MCP server.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var version = "dev" // set by GoReleaser

// errWriteGate exits with code 2 so scripts can tell "needs a licence" from a failure.
var errWriteGate = errors.New("write tools need a SafeBridge Enterprise licence")

func main() {
	err := newRoot().Execute()
	if errors.Is(err, errWriteGate) {
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "safebridge",
		Short:         "Turn existing REST and SOAP APIs into a safe, stateless MCP server",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(inspectCmd(), compileCmd(), initWritesCmd(), dryRunCmd(), serveCmd())
	return root
}
