package validate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const maxConfigBytes = 256 << 10 // 256 KiB

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// AgentConfig is one validated role configuration.
type AgentConfig struct {
	Argv       []string
	CliArgs    []string
	Model      string
	Reasoning  string
	InheritEnv []string
	Env        map[string]string
}

// VerificationConfig is the validated verification child configuration.
type VerificationConfig struct {
	InheritEnv []string
	Env        map[string]string
}

// MaxConcurrentDevelopers bounds simultaneously owned developer processes.
const MaxConcurrentDevelopers = 64

// Limits is the validated execution budget configuration.
type Limits struct {
	ConcurrentDevelopers     int `json:",omitempty"`
	DevelopmentAttempts      int
	TechnicalLeadCorrections int
	ReviewCycles             int
	AgentTimeout             time.Duration
	VerificationTimeout      time.Duration
	TaskTimeout              time.Duration
	RunTimeout               time.Duration
	DeveloperInvocations     int
	ReviewerInvocations      int
	DeveloperTokens          *int64
	ReviewerTokens           *int64
}

// SessionPolicy selects fresh or task-local reuse by invocation purpose.
// Developer turns default to fresh, review defaults to reuse and lead
// implementation defaults to fresh. Implementation and review sessions
// remain separate even after an override.
type SessionPolicy struct {
	Developer          string
	Review             string
	LeadImplementation string
}

// Config is a validated configuration with defaults applied.
type Config struct {
	Version      int
	Developer    AgentConfig
	Reviewer     AgentConfig
	Verification VerificationConfig
	Limits       Limits
	Sessions     SessionPolicy
}

func defaultLimits() Limits {
	return Limits{
		ConcurrentDevelopers:     1,
		DevelopmentAttempts:      3,
		TechnicalLeadCorrections: 2,
		ReviewCycles:             2,
		AgentTimeout:             mustDur("20m"),
		VerificationTimeout:      mustDur("5m"),
		TaskTimeout:              mustDur("60m"),
		RunTimeout:               mustDur("6h"),
		DeveloperInvocations:     30,
		ReviewerInvocations:      15,
	}
}

func defaultSessions() SessionPolicy {
	return SessionPolicy{
		Developer:          "fresh",
		Review:             "reuse",
		LeadImplementation: "fresh",
	}
}

func mustDur(s string) time.Duration {
	d, _ := time.ParseDuration(s)
	return d
}

// parseConfig validates raw config bytes strictly and applies defaults.
func parseConfig(data []byte) (Config, error) {
	var c Config
	if len(data) > maxConfigBytes {
		return c, fail("", fmt.Sprintf("config exceeds %d bytes", maxConfigBytes))
	}
	top, err := decodeTop(data, "config")
	if err != nil {
		return c, err
	}
	fields, _, err := objectFields(top, "")
	if err != nil {
		return c, err
	}
	allowed := map[string]bool{"version": true, "developer": true, "reviewer": true, "verification": true, "limits": true, "sessions": true}
	for k := range fields {
		if !allowed[k] {
			return c, fail(k, "unknown field")
		}
	}
	for _, k := range []string{"version", "developer", "reviewer"} {
		if _, ok := fields[k]; !ok {
			return c, fail(k, "missing required field")
		}
	}
	ver, err := expectInt(fields["version"], "version")
	if err != nil {
		return c, err
	}
	if ver != 1 {
		return c, fail("version", "unsupported version")
	}
	c.Version = 1
	dev, err := parseAgent(fields["developer"], "developer", true)
	if err != nil {
		return c, err
	}
	c.Developer = dev
	rev, err := parseAgent(fields["reviewer"], "reviewer", false)
	if err != nil {
		return c, err
	}
	c.Reviewer = rev
	if vRaw, ok := fields["verification"]; ok {
		v, err := parseVerification(vRaw, "verification")
		if err != nil {
			return c, err
		}
		c.Verification = v
	} else {
		c.Verification = VerificationConfig{InheritEnv: []string{}, Env: map[string]string{}}
	}
	lim := defaultLimits()
	if lRaw, ok := fields["limits"]; ok {
		if err := parseLimits(lRaw, &lim); err != nil {
			return c, err
		}
	}
	c.Limits = lim
	sess := defaultSessions()
	if sRaw, ok := fields["sessions"]; ok {
		if err := parseSessions(sRaw, &sess); err != nil {
			return c, err
		}
	}
	c.Sessions = sess
	// Cross-field: OpenCode variant plus reasoning.
	if strings.Contains(c.Developer.Model, "#") && c.Developer.Reasoning != "" {
		return c, fail("developer.reasoning", "must be empty when model embeds a variant")
	}
	return c, nil
}

func parseAgent(raw json.RawMessage, role string, isDeveloper bool) (AgentConfig, error) {
	var a AgentConfig
	a.Env = map[string]string{}
	fields, _, err := objectFields(raw, role)
	if err != nil {
		return a, err
	}
	allowed := map[string]bool{"argv": true, "cli_args": true, "model": true, "reasoning": true, "inherit_env": true, "env": true}
	for k := range fields {
		if !allowed[k] {
			return a, fail(role+"."+k, "unknown field")
		}
	}
	for _, k := range []string{"argv", "model"} {
		if _, ok := fields[k]; !ok {
			return a, fail(role+"."+k, "missing required field")
		}
	}
	argvRaw, err := arrayElements(fields["argv"], role+".argv")
	if err != nil {
		return a, err
	}
	if len(argvRaw) == 0 {
		return a, fail(role+".argv", "must be nonempty")
	}
	for i, r := range argvRaw {
		p := fmt.Sprintf("%s.argv[%d]", role, i)
		s, err := expectString(r, p)
		if err != nil {
			return a, err
		}
		if i == 0 && s == "" {
			return a, fail(p, "executable must be nonempty")
		}
		a.Argv = append(a.Argv, s)
	}
	model, err := expectString(fields["model"], role+".model")
	if err != nil {
		return a, err
	}
	if strings.TrimSpace(model) == "" {
		return a, fail(role+".model", "must be nonblank")
	}
	a.Model = model
	if rRaw, ok := fields["reasoning"]; ok {
		rs, err := expectString(rRaw, role+".reasoning")
		if err != nil {
			return a, err
		}
		a.Reasoning = rs
	} else {
		a.Reasoning = ""
	}
	if cRaw, ok := fields["cli_args"]; ok {
		cElems, err := arrayElements(cRaw, role+".cli_args")
		if err != nil {
			return a, err
		}
		for i, r := range cElems {
			p := fmt.Sprintf("%s.cli_args[%d]", role, i)
			s, err := expectString(r, p)
			if err != nil {
				return a, err
			}
			a.CliArgs = append(a.CliArgs, s)
		}
	} else {
		a.CliArgs = []string{}
	}
	if a.CliArgs == nil {
		a.CliArgs = []string{}
	}
	if err := checkCliArgs(role, a.CliArgs, isDeveloper); err != nil {
		return a, err
	}
	if hRaw, ok := fields["inherit_env"]; ok {
		hElems, err := arrayElements(hRaw, role+".inherit_env")
		if err != nil {
			return a, err
		}
		for i, r := range hElems {
			p := fmt.Sprintf("%s.inherit_env[%d]", role, i)
			s, err := expectString(r, p)
			if err != nil {
				return a, err
			}
			if !envKeyRe.MatchString(s) {
				return a, fail(p, "invalid environment key")
			}
			a.InheritEnv = append(a.InheritEnv, s)
		}
	} else {
		a.InheritEnv = []string{}
	}
	if a.InheritEnv == nil {
		a.InheritEnv = []string{}
	}
	if eRaw, ok := fields["env"]; ok {
		m, err := parseEnvMap(eRaw, role+".env")
		if err != nil {
			return a, err
		}
		a.Env = m
	}
	return a, nil
}

func parseVerification(raw json.RawMessage, path string) (VerificationConfig, error) {
	var v VerificationConfig
	v.Env = map[string]string{}
	fields, _, err := objectFields(raw, path)
	if err != nil {
		return v, err
	}
	for k := range fields {
		if k != "inherit_env" && k != "env" {
			return v, fail(path+"."+k, "unknown field")
		}
	}
	if hRaw, ok := fields["inherit_env"]; ok {
		elems, err := arrayElements(hRaw, path+".inherit_env")
		if err != nil {
			return v, err
		}
		for i, r := range elems {
			p := fmt.Sprintf("%s.inherit_env[%d]", path, i)
			s, err := expectString(r, p)
			if err != nil {
				return v, err
			}
			if !envKeyRe.MatchString(s) {
				return v, fail(p, "invalid environment key")
			}
			v.InheritEnv = append(v.InheritEnv, s)
		}
	} else {
		v.InheritEnv = []string{}
	}
	if v.InheritEnv == nil {
		v.InheritEnv = []string{}
	}
	if eRaw, ok := fields["env"]; ok {
		m, err := parseEnvMap(eRaw, path+".env")
		if err != nil {
			return v, err
		}
		v.Env = m
	}
	return v, nil
}

// parseEnvMap validates an env object without exposing values in errors.
func parseEnvMap(raw json.RawMessage, path string) (map[string]string, error) {
	out := map[string]string{}
	fields, _, err := objectFields(raw, path)
	if err != nil {
		return nil, err
	}
	for k, r := range fields {
		kp := path + "." + k
		// JSON object keys are already strings; validate key shape.
		if !envKeyRe.MatchString(k) {
			return nil, fail(kp, "invalid environment key")
		}
		if isNull(r) {
			return nil, fail(kp, "must not be null")
		}
		var s string
		if err := json.Unmarshal(r, &s); err != nil {
			return nil, fail(kp, "must be a string")
		}
		if strings.Contains(s, "\x00") {
			return nil, fail(kp, "must not contain NUL")
		}
		// Values may be empty; keys were checked. Do not include value.
		out[k] = s
	}
	return out, nil
}

func checkCliArgs(role string, args []string, isDeveloper bool) error {
	base := role + ".cli_args"
	if isDeveloper {
		// OpenCode: --agent NAME, --title TITLE, --archived at most once each.
		seen := map[string]bool{}
		i := 0
		for i < len(args) {
			tok := args[i]
			tokPath := fmt.Sprintf("%s[%d]", base, i)
			switch tok {
			case "--agent", "--title":
				if seen[tok] {
					return fail(tokPath, fmt.Sprintf("duplicate flag %q", tok))
				}
				seen[tok] = true
				if i+1 >= len(args) {
					return fail(tokPath, fmt.Sprintf("flag %q requires a value", tok))
				}
				val := args[i+1]
				if val == "" {
					return fail(fmt.Sprintf("%s[%d]", base, i+1), fmt.Sprintf("flag %q requires a nonempty value", tok))
				}
				if strings.Contains(val, "\x00") {
					return fail(fmt.Sprintf("%s[%d]", base, i+1), "must not contain NUL")
				}
				i += 2
			case "--archived":
				if seen[tok] {
					return fail(tokPath, fmt.Sprintf("duplicate flag %q", tok))
				}
				seen[tok] = true
				i++
			default:
				return fail(tokPath, fmt.Sprintf("unsupported flag %q", tok))
			}
		}
		return nil
	}
	// Reviewer (Codex): only --strict-config at most once.
	if len(args) == 0 {
		return nil
	}
	if len(args) == 1 && args[0] == "--strict-config" {
		return nil
	}
	for i, tok := range args {
		p := fmt.Sprintf("%s[%d]", base, i)
		if tok != "--strict-config" {
			return fail(p, fmt.Sprintf("unsupported flag %q", tok))
		}
		if i != 0 || len(args) != 1 {
			return fail(p, "duplicate flag \"--strict-config\"")
		}
	}
	return nil
}

func parseLimits(raw json.RawMessage, lim *Limits) error {
	const path = "limits"
	if isNull(raw) {
		return fail(path, "must not be null")
	}
	fields, _, err := objectFields(raw, path)
	if err != nil {
		return err
	}
	allowed := map[string]bool{
		"development_attempts": true, "technical_lead_corrections": true, "review_cycles": true, "agent_timeout": true,
		"verification_timeout": true, "task_timeout": true, "run_timeout": true,
		"developer_invocations": true, "reviewer_invocations": true,
		"developer_tokens": true, "reviewer_tokens": true, "concurrent_developers": true,
	}
	for k := range fields {
		if !allowed[k] {
			return fail(path+"."+k, "unknown field")
		}
	}
	if r, ok := fields["concurrent_developers"]; ok {
		n, err := expectInt(r, path+".concurrent_developers")
		if err != nil {
			return err
		}
		if n < 1 || n > MaxConcurrentDevelopers {
			return fail(path+".concurrent_developers", fmt.Sprintf("must be 1-%d", MaxConcurrentDevelopers))
		}
		lim.ConcurrentDevelopers = int(n)
	}
	if r, ok := fields["development_attempts"]; ok {
		n, err := expectInt(r, path+".development_attempts")
		if err != nil {
			return err
		}
		if n < 1 || n > 100 {
			return fail(path+".development_attempts", "must be 1-100")
		}
		lim.DevelopmentAttempts = int(n)
	}
	if r, ok := fields["review_cycles"]; ok {
		n, err := expectInt(r, path+".review_cycles")
		if err != nil {
			return err
		}
		if n < 1 || n > 100 {
			return fail(path+".review_cycles", "must be 1-100")
		}
		lim.ReviewCycles = int(n)
	}
	if r, ok := fields["technical_lead_corrections"]; ok {
		n, err := expectInt(r, path+".technical_lead_corrections")
		if err != nil {
			return err
		}
		if n < 1 || n > 100 {
			return fail(path+".technical_lead_corrections", "must be 1-100")
		}
		lim.TechnicalLeadCorrections = int(n)
	}
	if r, ok := fields["agent_timeout"]; ok {
		d, err := expectDur(r, path+".agent_timeout")
		if err != nil {
			return err
		}
		lim.AgentTimeout = d
	}
	if r, ok := fields["verification_timeout"]; ok {
		d, err := expectDur(r, path+".verification_timeout")
		if err != nil {
			return err
		}
		lim.VerificationTimeout = d
	}
	if r, ok := fields["task_timeout"]; ok {
		d, err := expectDur(r, path+".task_timeout")
		if err != nil {
			return err
		}
		if d > 24*time.Hour {
			return fail(path+".task_timeout", "must not exceed 24h")
		}
		lim.TaskTimeout = d
	}
	if r, ok := fields["run_timeout"]; ok {
		d, err := expectDur(r, path+".run_timeout")
		if err != nil {
			return err
		}
		if d > 7*24*time.Hour {
			return fail(path+".run_timeout", "must not exceed 168h")
		}
		lim.RunTimeout = d
	}
	if r, ok := fields["developer_invocations"]; ok {
		n, err := expectInt(r, path+".developer_invocations")
		if err != nil {
			return err
		}
		if n < 1 || n > 10000 {
			return fail(path+".developer_invocations", "must be 1-10000")
		}
		lim.DeveloperInvocations = int(n)
	}
	if r, ok := fields["reviewer_invocations"]; ok {
		n, err := expectInt(r, path+".reviewer_invocations")
		if err != nil {
			return err
		}
		if n < 1 || n > 10000 {
			return fail(path+".reviewer_invocations", "must be 1-10000")
		}
		lim.ReviewerInvocations = int(n)
	}
	if r, ok := fields["developer_tokens"]; ok {
		v, present, err := expectTokenLimit(r, path+".developer_tokens")
		if err != nil {
			return err
		}
		if !present {
			lim.DeveloperTokens = nil
		} else {
			vv := v
			lim.DeveloperTokens = &vv
		}
	}
	if r, ok := fields["reviewer_tokens"]; ok {
		v, present, err := expectTokenLimit(r, path+".reviewer_tokens")
		if err != nil {
			return err
		}
		if !present {
			lim.ReviewerTokens = nil
		} else {
			vv := v
			lim.ReviewerTokens = &vv
		}
	}
	return nil
}

func expectDur(raw json.RawMessage, path string) (time.Duration, error) {
	s, err := expectString(raw, path)
	if err != nil {
		return 0, err
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fail(path, "must be a positive Go duration")
	}
	return d, nil
}

// expectTokenLimit allows explicit null (absent limit). Returns value and present flag.
func expectTokenLimit(raw json.RawMessage, path string) (int64, bool, error) {
	if isNull(raw) {
		return 0, false, nil
	}
	trim := string(bytes.TrimSpace(raw))
	p := trim
	if strings.HasPrefix(p, "-") || strings.HasPrefix(p, "+") {
		// Let expectInt handle sign then range-check positive.
	}
	n, err := expectInt(raw, path)
	if err != nil {
		return 0, false, err
	}
	_ = p
	if n <= 0 {
		return 0, false, fail(path, "must be a positive token limit or null")
	}
	return n, true, nil
}

func parseSessions(raw json.RawMessage, sess *SessionPolicy) error {
	const path = "sessions"
	if isNull(raw) {
		return fail(path, "must not be null")
	}
	fields, _, err := objectFields(raw, path)
	if err != nil {
		return err
	}
	allowed := map[string]bool{"developer": true, "review": true, "lead_implementation": true}
	for k := range fields {
		if !allowed[k] {
			return fail(path+"."+k, "unknown field")
		}
	}
	for _, k := range []string{"developer", "review", "lead_implementation"} {
		r, ok := fields[k]
		if !ok {
			continue
		}
		s, err := expectString(r, path+"."+k)
		if err != nil {
			return err
		}
		if s != "fresh" && s != "reuse" {
			return fail(path+"."+k, "must be \"fresh\" or \"reuse\"")
		}
		switch k {
		case "developer":
			sess.Developer = s
		case "review":
			sess.Review = s
		case "lead_implementation":
			sess.LeadImplementation = s
		}
	}
	return nil
}
