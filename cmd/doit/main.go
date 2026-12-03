// Command doit is a deterministic CLI orchestrator for plan-driven
// software development across AI coding agents.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/FraOre/doit/internal/validate"
)

// version is the deterministic bootstrap version.
const version = "dev"

const topHelp = `Usage: doit <command>

Commands
  help [COMMAND]  Show help
  version         Show the doit version
  validate        Validate a plan and print approval inputs
`

const helpHelpUsage = "Usage: doit help [COMMAND]\n"
const versionUsage = "Usage: doit version\n"
const validateUsage = "Usage: doit [--state-dir DIR] validate --plan FILE [--repo DIR] [--config FILE] [--base REV] [--json]\n"

// run dispatches CLI arguments and reports the process exit status.
// Success writes only to stdout, invalid usage only to stderr.
func run(args []string, stdout, stderr io.Writer) int {
	globalStateDir := ""
	rest := args
	if len(rest) >= 1 && rest[0] == "--state-dir" {
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "missing value for --state-dir")
			return 2
		}
		globalStateDir = rest[1]
		rest = rest[2:]
	}
	if len(rest) == 0 {
		fmt.Fprint(stdout, topHelp)
		return 0
	}
	switch rest[0] {
	case "help":
		return runHelp(rest[1:], stdout, stderr)
	case "version":
		if len(rest) > 1 {
			fmt.Fprintf(stderr, "too many arguments %q\n", rest[1])
			return 2
		}
		if globalStateDir != "" {
			fmt.Fprintln(stderr, "--state-dir is not supported for version")
			return 2
		}
		fmt.Fprintf(stdout, "doit %s\n", version)
		return 0
	case "validate":
		return runValidate(globalStateDir, rest[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", rest[0])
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
	case "validate":
		fmt.Fprint(stdout, validateUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown help topic %q\n", args[0])
		return 2
	}
}

type validateFlags struct {
	stateDir string
	plan     string
	repo     string
	config   string
	base     string
	json     bool
}

func runValidate(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	f := validateFlags{stateDir: globalStateDir}
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "--plan":
			if f.plan != "" {
				fmt.Fprintln(stderr, "duplicate --plan")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --plan")
				return 2
			}
			f.plan = args[i+1]
			i += 2
		case "--repo":
			if f.repo != "" {
				fmt.Fprintln(stderr, "duplicate --repo")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --repo")
				return 2
			}
			f.repo = args[i+1]
			i += 2
		case "--config":
			if f.config != "" {
				fmt.Fprintln(stderr, "duplicate --config")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --config")
				return 2
			}
			f.config = args[i+1]
			i += 2
		case "--base":
			if f.base != "" {
				fmt.Fprintln(stderr, "duplicate --base")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --base")
				return 2
			}
			f.base = args[i+1]
			i += 2
		case "--json":
			if f.json {
				fmt.Fprintln(stderr, "duplicate --json")
				return 2
			}
			f.json = true
			i++
		case "--state-dir":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --state-dir")
				return 2
			}
			f.stateDir = args[i+1]
			i += 2
		case "--":
			i++
			if i < len(args) {
				fmt.Fprintf(stderr, "too many arguments %q\n", args[i])
				return 2
			}
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(stderr, "unknown flag %q\n", a)
				return 2
			}
			fmt.Fprintf(stderr, "too many arguments %q\n", a)
			return 2
		}
	}
	if f.plan == "" {
		fmt.Fprintln(stderr, "missing required --plan")
		return 2
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, "validate: cannot determine working directory")
		return 2
	}
	res, err := validate.Validate(validate.Options{
		InvokingDir: wd,
		PlanFile:    f.plan,
		RepoDir:     f.repo,
		ConfigFile:  f.config,
		BaseRev:     f.base,
		StateDir:    f.stateDir,
		ParentEnv:   os.Environ(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "validate: %s\n", err.Error())
		return 2
	}
	if f.json {
		obj := map[string]any{
			"version":         1,
			"approval_digest": res.ApprovalDigest,
			"plan_sha256":     res.PlanSHA256,
			"config_sha256":   res.ConfigSHA256,
			"base_commit":     res.BaseCommit,
			"task_order":      res.TaskOrder,
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(obj); err != nil {
			fmt.Fprintln(stderr, "validate: cannot render output")
			return 2
		}
		fmt.Fprint(stdout, buf.String())
		return 0
	}
	fmt.Fprintf(stdout, "approval_digest: %s\n", res.ApprovalDigest)
	fmt.Fprintf(stdout, "plan_sha256: %s\n", res.PlanSHA256)
	fmt.Fprintf(stdout, "config_sha256: %s\n", res.ConfigSHA256)
	fmt.Fprintf(stdout, "base_commit: %s\n", res.BaseCommit)
	fmt.Fprintf(stdout, "task_order: %s\n", strings.Join(res.TaskOrder, ","))
	fmt.Fprintf(stdout, "repo_root: %s\n", res.RepoRoot)
	fmt.Fprintf(stdout, "config_path: %s\n", res.ConfigPath)
	fmt.Fprintf(stdout, "state_root: %s\n", res.StateRoot)
	fmt.Fprintf(stdout, "git_path: %s\n", res.GitPath)
	fmt.Fprintf(stdout, "git_sha256: %s\n", res.GitSHA256)
	fmt.Fprintf(stdout, "developer_path: %s\n", res.DevPath)
	fmt.Fprintf(stdout, "developer_sha256: %s\n", res.DevSHA256)
	fmt.Fprintf(stdout, "reviewer_path: %s\n", res.RevPath)
	fmt.Fprintf(stdout, "reviewer_sha256: %s\n", res.RevSHA256)
	for i := range res.GatePaths {
		fmt.Fprintf(stdout, "verification[%d]_path: %s\n", i, res.GatePaths[i])
		fmt.Fprintf(stdout, "verification[%d]_sha256: %s\n", i, res.GateSHA256[i])
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
