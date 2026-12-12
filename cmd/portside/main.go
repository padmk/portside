// Command portside keeps local dev servers running in one place.
package main

import (
	"os"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/cli"
	"github.com/padmk/portside/internal/shim"
)

// version is set at build time with -ldflags "-X main.version=1.2.3".
var version string

func main() {
	// The shim and its start gate come first: they run nothing of the
	// command line interface, and the gate's contract is frozen.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "shim-gate":
			os.Exit(shim.GateMain(os.Args[2:]))
		case "shim":
			os.Exit(shim.Main(os.Args[2:]))
		}
	}
	if version != "" {
		app.Version = version
	}
	os.Exit(cli.Main(os.Args[1:]))
}
