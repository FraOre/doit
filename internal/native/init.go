package native

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Template returns the private local configuration template for `init`.
// It mirrors the CLI specification example and uses absolute placeholder
// entrypoints so validation can resolve them once the operator fills in
// real paths. Model values are placeholders the operator replaces with the
// approved native identifiers.
func Template() []byte {
	cfg := map[string]any{
		"version": 1,
		"developer": map[string]any{
			"argv":        []string{"/absolute/path/to/opencode-wrapper", "--profile", "work"},
			"cli_args":    []string{"--agent", "build"},
			"model":       "provider/model",
			"reasoning":   "",
			"inherit_env": []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"},
			"env":         map[string]string{"WRAPPER_MODE": "batch"},
		},
		"reviewer": map[string]any{
			"argv":        []string{"codex"},
			"cli_args":    []string{},
			"model":       "gpt-6.2-sol",
			"reasoning":   "medium",
			"inherit_env": []string{"CODEX_HOME"},
			"env":         map[string]string{},
		},
		"verification": map[string]any{
			"inherit_env": []string{},
			"env":         map[string]string{},
		},
		"limits": map[string]any{
			"concurrent_developers":      1,
			"development_attempts":       3,
			"technical_lead_corrections": 2,
			"review_cycles":              2,
			"agent_timeout":              "20m",
			"verification_timeout":       "5m",
			"task_timeout":               "60m",
			"run_timeout":                "6h",
			"developer_invocations":      30,
			"reviewer_invocations":       15,
			"developer_tokens":           nil,
			"reviewer_tokens":            nil,
		},
		"sessions": map[string]any{
			"developer":           "fresh",
			"review":              "reuse",
			"lead_implementation": "fresh",
		},
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	b = append(b, '\n')
	return b
}

// TemplateVersion reports the config version carried by the template.
func TemplateVersion() int { return 1 }

// WarnUntracked describes why an init target needs a warning. The caller
// decides the tracked/ignored evidence; this helper keeps the message
// stable for tests and CLI output.
func WarnUntracked(tracked bool, ignored bool, path string) string {
	switch {
	case tracked:
		return fmt.Sprintf("warning: config path %s is tracked by git; prefer an ignored private location", path)
	case !ignored:
		return fmt.Sprintf("warning: config path %s is not ignored by git; it may be committed accidentally", path)
	default:
		return ""
	}
}

// ValidateTemplate parses the template bytes with the same strict shape the
// configuration validator enforces at the top level. It is a smoke check
// that the template stays parseable; full validation happens in validate.
func ValidateTemplate() error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(Template(), &top); err != nil {
		return fmt.Errorf("native: template is not valid JSON: %v", err)
	}
	for _, k := range []string{"version", "developer", "reviewer"} {
		if _, ok := top[k]; !ok {
			return fmt.Errorf("native: template is missing %q", k)
		}
	}
	if strings.TrimSpace(string(top["version"])) == "" {
		return fmt.Errorf("native: template version is empty")
	}
	return nil
}

// WriteInitFile creates the private local configuration template at path.
// It refuses to overwrite an existing file and installs owner-only
// permissions. The caller warns about tracked/unignored locations before
// calling this helper.
func WriteInitFile(configPath string) error {
	if strings.TrimSpace(configPath) == "" {
		return fmt.Errorf("native: config path is required")
	}
	clean := filepath.Clean(configPath)
	if dir := filepath.Dir(clean); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("native: cannot create config directory: %v", err)
		}
	}
	f, err := os.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("native: config file already exists: %s", clean)
		}
		return fmt.Errorf("native: cannot write config template: %v", err)
	}
	created := true
	defer func() {
		if created {
			_ = os.Remove(clean)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("native: cannot set config permissions: %v", err)
	}
	if _, err := f.Write(Template()); err != nil {
		_ = f.Close()
		return fmt.Errorf("native: cannot write config template: %v", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("native: cannot write config template: %v", err)
	}
	created = false
	return nil
}
