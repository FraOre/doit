package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	maxEnvelopeBytes = 16 << 10
	maxFieldBytes    = 1 << 10
	maxFindings      = 12
	maxDecisions     = 8
)

// Handoff is the self-contained correction payload every changes_requested
// verdict must carry.
type Handoff struct {
	Defects                 string `json:"defects"`
	AffectedFiles           string `json:"affected_files"`
	RecommendedFixes        string `json:"recommended_fixes"`
	PreservationConstraints string `json:"preservation_constraints"`
	AcceptanceCriteria      string `json:"acceptance_criteria"`
	RegressionTests         string `json:"regression_tests"`
}

// Finding is one normalized review finding.
type Finding struct {
	ID        string `json:"id"`
	Severity  string `json:"severity"`
	Criterion int    `json:"criterion"`
	Evidence  string `json:"evidence"`
	Action    string `json:"action"`
}

func failPayload(path, reason string) error {
	if path == "" {
		return fmt.Errorf("payload: %s", reason)
	}
	return fmt.Errorf("payload: %s: %s", path, reason)
}

func decodeOne(data []byte, what string) (json.RawMessage, error) {
	if len(data) > maxEnvelopeBytes {
		return nil, failPayload("", what+" exceeds 16 KiB")
	}
	if !utf8.Valid(data) {
		return nil, failPayload("", what+" is not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var v json.RawMessage
	if err := dec.Decode(&v); err != nil {
		return nil, failPayload("", what+" is malformed: "+shortErr(err))
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != nil {
		if err.Error() != "EOF" {
			return nil, failPayload("", what+" is malformed: "+shortErr(err))
		}
	} else {
		return nil, failPayload("", what+" has trailing JSON content")
	}
	trim := bytes.TrimSpace(v)
	if len(trim) == 0 || string(trim) == "null" {
		return nil, failPayload("", what+" must be an object")
	}
	return v, nil
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

func objectFieldsStrict(raw json.RawMessage, path string) (map[string]json.RawMessage, error) {
	trim := bytes.TrimSpace(raw)
	if string(trim) == "null" {
		return nil, failPayload(path, "must not be null")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, failPayload(path, "must be an object")
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return nil, failPayload(path, "must be an object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, failPayload(path, "malformed object")
		}
		key, ok := ktok.(string)
		if !ok {
			return nil, failPayload(path, "malformed object key")
		}
		full := key
		if path != "" {
			full = path + "." + key
		}
		if _, exists := fields[key]; exists {
			return nil, failPayload(full, "duplicate key")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, failPayload(full, "malformed value: "+shortErr(err))
		}
		fields[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, failPayload(path, "malformed object")
	}
	if dec.More() {
		return nil, failPayload(path, "malformed object")
	}
	return fields, nil
}

func arrayStrict(raw json.RawMessage, path string) ([]json.RawMessage, error) {
	trim := bytes.TrimSpace(raw)
	if string(trim) == "null" {
		return nil, failPayload(path, "must not be null")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, failPayload(path, "must be an array")
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '[' {
		return nil, failPayload(path, "must be an array")
	}
	var out []json.RawMessage
	for dec.More() {
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, failPayload(path, "malformed array element: "+shortErr(err))
		}
		out = append(out, v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, failPayload(path, "malformed array")
	}
	if out == nil {
		out = []json.RawMessage{}
	}
	return out, nil
}

func isNullRaw(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

func expectPayloadString(raw json.RawMessage, path string) (string, error) {
	if isNullRaw(raw) {
		return "", failPayload(path, "must not be null")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", failPayload(path, "must be a string")
	}
	if !utf8.ValidString(s) {
		return "", failPayload(path, "is not valid UTF-8")
	}
	if strings.Contains(s, "\x00") {
		return "", failPayload(path, "must not contain NUL")
	}
	return s, nil
}

func expectPayloadInt(raw json.RawMessage, path string) (int64, error) {
	if isNullRaw(raw) {
		return 0, failPayload(path, "must not be null")
	}
	trim := string(bytes.TrimSpace(raw))
	if trim == "" {
		return 0, failPayload(path, "must be an integer")
	}
	p := trim
	if p[0] == '-' || p[0] == '+' {
		p = p[1:]
	}
	if p == "" {
		return 0, failPayload(path, "must be an integer")
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return 0, failPayload(path, "must be an integer")
		}
	}
	var n json.Number = json.Number(trim)
	i64, err := n.Int64()
	if err != nil {
		return 0, failPayload(path, "must be an integer")
	}
	return i64, nil
}

func checkNonblank(s, path string) error {
	if strings.TrimSpace(s) == "" {
		return failPayload(path, "must be nonblank")
	}
	return nil
}

func checkBounded(s, path string) error {
	if len(s) > maxFieldBytes {
		return failPayload(path, "exceeds 1 KiB")
	}
	return nil
}

// ValidateDeveloperEnvelope strictly validates one developer final envelope
// and binds it to the expected task and operation.
func ValidateDeveloperEnvelope(raw []byte, taskID, opID string) (outcome, summary, blockReason string, err error) {
	v, err := decodeOne(raw, "developer envelope")
	if err != nil {
		return "", "", "", err
	}
	fields, err := objectFieldsStrict(v, "")
	if err != nil {
		return "", "", "", err
	}
	allowed := map[string]bool{"version": true, "task_id": true, "operation_id": true, "outcome": true, "summary": true, "block_reason": true}
	for k := range fields {
		if !allowed[k] {
			return "", "", "", failPayload(k, "unknown field")
		}
	}
	for _, k := range []string{"version", "task_id", "operation_id", "outcome", "summary", "block_reason"} {
		if _, ok := fields[k]; !ok {
			return "", "", "", failPayload(k, "missing required field")
		}
	}
	ver, err := expectPayloadInt(fields["version"], "version")
	if err != nil {
		return "", "", "", err
	}
	if ver != 1 {
		return "", "", "", failPayload("version", "unsupported version")
	}
	gotTask, err := expectPayloadString(fields["task_id"], "task_id")
	if err != nil {
		return "", "", "", err
	}
	if gotTask != taskID {
		return "", "", "", failPayload("task_id", "does not match the active task")
	}
	gotOp, err := expectPayloadString(fields["operation_id"], "operation_id")
	if err != nil {
		return "", "", "", err
	}
	if gotOp != opID {
		return "", "", "", failPayload("operation_id", "does not match the active operation")
	}
	outcome, err = expectPayloadString(fields["outcome"], "outcome")
	if err != nil {
		return "", "", "", err
	}
	if outcome != "ready" && outcome != "blocked" {
		return "", "", "", failPayload("outcome", "must be \"ready\" or \"blocked\"")
	}
	summary, err = expectPayloadString(fields["summary"], "summary")
	if err != nil {
		return "", "", "", err
	}
	if err := checkNonblank(summary, "summary"); err != nil {
		return "", "", "", err
	}
	if err := checkBounded(summary, "summary"); err != nil {
		return "", "", "", err
	}
	blockReason, err = expectPayloadString(fields["block_reason"], "block_reason")
	if err != nil {
		return "", "", "", err
	}
	if err := checkBounded(blockReason, "block_reason"); err != nil {
		return "", "", "", err
	}
	switch outcome {
	case "ready":
		if strings.TrimSpace(blockReason) != "" {
			return "", "", "", failPayload("block_reason", "must be empty when outcome is ready")
		}
	case "blocked":
		if err := checkNonblank(blockReason, "block_reason"); err != nil {
			return "", "", "", err
		}
	}
	return outcome, summary, blockReason, nil
}

// ValidateReviewVerdict strictly validates one structured review verdict,
// binds it to the expected task, operation and candidate, and returns the
// normalized verdict with its handoff, findings and decisions.
func ValidateReviewVerdict(raw []byte, taskID, opID, candidate string, criteriaCount int) (verdict, summary, blockReason string, findings []Finding, decisions []string, handoff Handoff, err error) {
	v, err := decodeOne(raw, "review verdict")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	fields, err := objectFieldsStrict(v, "")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	allowed := map[string]bool{"version": true, "task_id": true, "operation_id": true, "candidate_commit": true, "verdict": true, "summary": true, "block_reason": true, "findings": true, "decisions": true, "correction_handoff": true}
	for k := range fields {
		if !allowed[k] {
			return "", "", "", nil, nil, Handoff{}, failPayload(k, "unknown field")
		}
	}
	for _, k := range []string{"version", "task_id", "operation_id", "candidate_commit", "verdict", "summary", "block_reason", "findings", "decisions", "correction_handoff"} {
		if _, ok := fields[k]; !ok {
			return "", "", "", nil, nil, Handoff{}, failPayload(k, "missing required field")
		}
	}
	ver, err := expectPayloadInt(fields["version"], "version")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if ver != 1 {
		return "", "", "", nil, nil, Handoff{}, failPayload("version", "unsupported version")
	}
	gotTask, err := expectPayloadString(fields["task_id"], "task_id")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if gotTask != taskID {
		return "", "", "", nil, nil, Handoff{}, failPayload("task_id", "does not match the active task")
	}
	gotOp, err := expectPayloadString(fields["operation_id"], "operation_id")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if gotOp != opID {
		return "", "", "", nil, nil, Handoff{}, failPayload("operation_id", "does not match the active review")
	}
	gotCand, err := expectPayloadString(fields["candidate_commit"], "candidate_commit")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if gotCand != candidate {
		return "", "", "", nil, nil, Handoff{}, failPayload("candidate_commit", "does not match the reviewed candidate")
	}
	verdict, err = expectPayloadString(fields["verdict"], "verdict")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if verdict != "approved" && verdict != "changes_requested" && verdict != "blocked" {
		return "", "", "", nil, nil, Handoff{}, failPayload("verdict", "must be \"approved\", \"changes_requested\" or \"blocked\"")
	}
	summary, err = expectPayloadString(fields["summary"], "summary")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if err := checkNonblank(summary, "summary"); err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if err := checkBounded(summary, "summary"); err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	blockReason, err = expectPayloadString(fields["block_reason"], "block_reason")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if err := checkBounded(blockReason, "block_reason"); err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	// Findings.
	fRaw, err := arrayStrict(fields["findings"], "findings")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if len(fRaw) > maxFindings {
		return "", "", "", nil, nil, Handoff{}, failPayload("findings", "must have at most 12 entries")
	}
	seenIDs := map[string]bool{}
	for i, r := range fRaw {
		base := fmt.Sprintf("findings[%d]", i)
		fm, err := objectFieldsStrict(r, base)
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		for _, k := range []string{"id", "severity", "criterion", "evidence", "action"} {
			if _, ok := fm[k]; !ok {
				return "", "", "", nil, nil, Handoff{}, failPayload(base+"."+k, "missing required field")
			}
		}
		for k := range fm {
			switch k {
			case "id", "severity", "criterion", "evidence", "action":
			default:
				return "", "", "", nil, nil, Handoff{}, failPayload(base+"."+k, "unknown field")
			}
		}
		id, err := expectPayloadString(fm["id"], base+".id")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if err := checkNonblank(id, base+".id"); err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if seenIDs[id] {
			return "", "", "", nil, nil, Handoff{}, failPayload(base+".id", "duplicate finding ID")
		}
		seenIDs[id] = true
		sev, err := expectPayloadString(fm["severity"], base+".severity")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if sev != "blocking" && sev != "improvement" && sev != "suggestion" {
			return "", "", "", nil, nil, Handoff{}, failPayload(base+".severity", "must be \"blocking\", \"improvement\" or \"suggestion\"")
		}
		crit, err := expectPayloadInt(fm["criterion"], base+".criterion")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if crit < 0 || (criteriaCount >= 0 && crit > int64(criteriaCount)) {
			return "", "", "", nil, nil, Handoff{}, failPayload(base+".criterion", "criterion is out of range")
		}
		ev, err := expectPayloadString(fm["evidence"], base+".evidence")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if err := checkNonblank(ev, base+".evidence"); err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if err := checkBounded(ev, base+".evidence"); err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		act, err := expectPayloadString(fm["action"], base+".action")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if err := checkNonblank(act, base+".action"); err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if err := checkBounded(act, base+".action"); err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		findings = append(findings, Finding{ID: id, Severity: sev, Criterion: int(crit), Evidence: ev, Action: act})
	}
	// Decisions.
	dRaw, err := arrayStrict(fields["decisions"], "decisions")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if len(dRaw) > maxDecisions {
		return "", "", "", nil, nil, Handoff{}, failPayload("decisions", "must have at most 8 entries")
	}
	for i, r := range dRaw {
		p := fmt.Sprintf("decisions[%d]", i)
		s, err := expectPayloadString(r, p)
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if err := checkNonblank(s, p); err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if err := checkBounded(s, p); err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		decisions = append(decisions, s)
	}
	if decisions == nil {
		decisions = []string{}
	}
	if findings == nil {
		findings = []Finding{}
	}
	// Handoff.
	hm, err := objectFieldsStrict(fields["correction_handoff"], "correction_handoff")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	for _, k := range []string{"defects", "affected_files", "recommended_fixes", "preservation_constraints", "acceptance_criteria", "regression_tests"} {
		if _, ok := hm[k]; !ok {
			return "", "", "", nil, nil, Handoff{}, failPayload("correction_handoff."+k, "missing required field")
		}
	}
	for k := range hm {
		switch k {
		case "defects", "affected_files", "recommended_fixes", "preservation_constraints", "acceptance_criteria", "regression_tests":
		default:
			return "", "", "", nil, nil, Handoff{}, failPayload("correction_handoff."+k, "unknown field")
		}
	}
	getH := func(k string) (string, error) {
		s, err := expectPayloadString(hm[k], "correction_handoff."+k)
		if err != nil {
			return "", err
		}
		if err := checkBounded(s, "correction_handoff."+k); err != nil {
			return "", err
		}
		return s, nil
	}
	for _, k := range []string{"defects", "affected_files", "recommended_fixes", "preservation_constraints", "acceptance_criteria", "regression_tests"} {
		v, err := getH(k)
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		switch k {
		case "defects":
			handoff.Defects = v
		case "affected_files":
			handoff.AffectedFiles = v
		case "recommended_fixes":
			handoff.RecommendedFixes = v
		case "preservation_constraints":
			handoff.PreservationConstraints = v
		case "acceptance_criteria":
			handoff.AcceptanceCriteria = v
		case "regression_tests":
			handoff.RegressionTests = v
		}
	}
	handoffEmpty := strings.TrimSpace(handoff.Defects) == "" && strings.TrimSpace(handoff.AffectedFiles) == "" && strings.TrimSpace(handoff.RecommendedFixes) == "" && strings.TrimSpace(handoff.PreservationConstraints) == "" && strings.TrimSpace(handoff.AcceptanceCriteria) == "" && strings.TrimSpace(handoff.RegressionTests) == ""
	handoffComplete := strings.TrimSpace(handoff.Defects) != "" && strings.TrimSpace(handoff.AffectedFiles) != "" && strings.TrimSpace(handoff.RecommendedFixes) != "" && strings.TrimSpace(handoff.PreservationConstraints) != "" && strings.TrimSpace(handoff.AcceptanceCriteria) != "" && strings.TrimSpace(handoff.RegressionTests) != ""
	blocking := 0
	for _, f := range findings {
		if f.Severity == "blocking" {
			blocking++
		}
	}
	switch verdict {
	case "approved":
		if blocking != 0 {
			return "", "", "", nil, nil, Handoff{}, failPayload("verdict", "approved must not contain blocking findings")
		}
		if strings.TrimSpace(blockReason) != "" {
			return "", "", "", nil, nil, Handoff{}, failPayload("block_reason", "must be empty when verdict is approved")
		}
		if !handoffEmpty {
			return "", "", "", nil, nil, Handoff{}, failPayload("correction_handoff", "must be empty when verdict is approved")
		}
	case "changes_requested":
		if blocking == 0 {
			return "", "", "", nil, nil, Handoff{}, failPayload("verdict", "changes_requested requires at least one blocking finding")
		}
		if strings.TrimSpace(blockReason) != "" {
			return "", "", "", nil, nil, Handoff{}, failPayload("block_reason", "must be empty when verdict is changes_requested")
		}
		if !handoffComplete {
			return "", "", "", nil, nil, Handoff{}, failPayload("correction_handoff", "changes_requested requires a complete handoff")
		}
	case "blocked":
		if strings.TrimSpace(blockReason) == "" {
			return "", "", "", nil, nil, Handoff{}, failPayload("block_reason", "must be nonblank when verdict is blocked")
		}
		if !handoffEmpty {
			return "", "", "", nil, nil, Handoff{}, failPayload("correction_handoff", "must be empty when verdict is blocked")
		}
	}
	return verdict, summary, blockReason, findings, decisions, handoff, nil
}

// HandoffComplete reports whether every handoff field is nonblank.
func HandoffComplete(h Handoff) bool {
	return strings.TrimSpace(h.Defects) != "" && strings.TrimSpace(h.AffectedFiles) != "" && strings.TrimSpace(h.RecommendedFixes) != "" && strings.TrimSpace(h.PreservationConstraints) != "" && strings.TrimSpace(h.AcceptanceCriteria) != "" && strings.TrimSpace(h.RegressionTests) != ""
}
