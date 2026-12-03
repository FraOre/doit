package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestVersionAndHelp(t *testing.T) {
	topHelp := "Usage: doit <command>\n\nCommands\n  help [COMMAND]  Show help\n  version         Show the doit version\n"
	tests := []struct {
		name       string
		args       []string
		wantStatus int
		wantStdout string
		wantStderr string
	}{
		{name: "no args prints top help", args: nil, wantStatus: 0, wantStdout: topHelp},
		{name: "help prints top help", args: []string{"help"}, wantStatus: 0, wantStdout: topHelp},
		{name: "help help prints usage", args: []string{"help", "help"}, wantStatus: 0, wantStdout: "Usage: doit help [COMMAND]\n"},
		{name: "help version prints usage", args: []string{"help", "version"}, wantStatus: 0, wantStdout: "Usage: doit version\n"},
		{name: "version prints dev", args: []string{"version"}, wantStatus: 0, wantStdout: "doit dev\n"},
		{name: "unknown help topic", args: []string{"help", "unknown"}, wantStatus: 2, wantStderr: "unknown"},
		{name: "help version extra", args: []string{"help", "version", "extra"}, wantStatus: 2, wantStderr: "extra"},
		{name: "version extra", args: []string{"version", "extra"}, wantStatus: 2, wantStderr: "extra"},
		{name: "unknown command", args: []string{"unknown"}, wantStatus: 2, wantStderr: "unknown"},
		{name: "planned command rejected", args: []string{"start"}, wantStatus: 2, wantStderr: "start"},
	}

	var helpOutputs []string
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			got := run(tt.args, &stdout, &stderr)
			if got != tt.wantStatus {
				t.Fatalf("run(%q) status = %d, want %d", tt.args, got, tt.wantStatus)
			}
			if stdout.String() != tt.wantStdout {
				t.Fatalf("run(%q) stdout = %q, want %q", tt.args, stdout.String(), tt.wantStdout)
			}
			if tt.wantStatus == 0 {
				if stderr.String() != "" {
					t.Fatalf("run(%q) stderr = %q, want empty", tt.args, stderr.String())
				}
				if stdout.String() == "" {
					t.Fatalf("run(%q) stdout is empty", tt.args)
				}
			} else {
				if stdout.String() != "" {
					t.Fatalf("run(%q) stdout = %q, want empty on error", tt.args, stdout.String())
				}
				if stderr.String() != tt.wantStderr && !strings.Contains(stderr.String(), tt.wantStderr) {
					t.Fatalf("run(%q) stderr = %q, want it to mention %q", tt.args, stderr.String(), tt.wantStderr)
				}
				if !strings.HasSuffix(stderr.String(), "\n") {
					t.Fatalf("run(%q) stderr = %q, want trailing newline", tt.args, stderr.String())
				}
			}
			if tt.name == "no args prints top help" || tt.name == "help prints top help" {
				helpOutputs = append(helpOutputs, stdout.String())
			}
		})
	}

	if len(helpOutputs) == 2 && helpOutputs[0] != helpOutputs[1] {
		t.Fatalf("top-level help differs between empty argv and help: %q vs %q", helpOutputs[0], helpOutputs[1])
	}
}
