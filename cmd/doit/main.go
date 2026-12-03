// Command doit is a deterministic CLI orchestrator for plan-driven
// software development across AI coding agents.
package main

import (
	"fmt"
	"io"
	"os"
)

// version is the deterministic bootstrap version.
const version = "dev"

const topHelp = `Usage: doit <command>

Commands
  help [COMMAND]  Show help
  version         Show the doit version
`

const helpHelpUsage = "Usage: doit help [COMMAND]\n"
const versionUsage = "Usage: doit version\n"

// run dispatches CLI arguments and reports the process exit status.
// Success writes only to stdout, invalid usage only to stderr.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, topHelp)
		return 0
	}
	switch args[0] {
	case "help":
		return runHelp(args[1:], stdout, stderr)
	case "version":
		if len(args) > 1 {
			fmt.Fprintf(stderr, "too many arguments %q\n", args[1])
			return 2
		}
		fmt.Fprintf(stdout, "doit %s\n", version)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", args[0])
		return 2
	}
}

func runHelp(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, topHelp)
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintf(stderr, "too many arguments %q\n", args[1])
		return 2
	}
	switch args[0] {
	case "help":
		fmt.Fprint(stdout, helpHelpUsage)
		return 0
	case "version":
		fmt.Fprint(stdout, versionUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown help topic %q\n", args[0])
		return 2
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
