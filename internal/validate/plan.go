package validate

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	maxPlanBytes    = 1 << 20  // 1 MiB
	maxTaskEnvelope = 10 << 10 // 10 KiB
	maxTasks        = 256
	maxGatePerTask  = 16
	minGatePerTask  = 1
)

var slugRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var convRe = regexp.MustCompile(`^(feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert)(\([^()\r\n]+\))?(!)?: [^\r\n]+$`)

// Gate is one verification command.
type Gate struct {
	Name    string
	Argv    []string
	Cwd     string
	Timeout time.Duration
	HasTime bool
}

// Task is one validated plan task.
type Task struct {
	ID                 string
	Title              string
	Instructions       string
	DependsOn          []string
	AcceptanceCriteria []string
	Constraints        []string
	CommitMessage      string
	Verification       []Gate
}

// Plan is a validated development plan.
type Plan struct {
	Version    int
	Title      string
	Objectives []string
	Tasks      []Task
	TaskOrder  []string
}

// parsePlan validates raw plan bytes strictly.
func parsePlan(data []byte) (Plan, string, error) {
	var p Plan
	if len(data) > maxPlanBytes {
		return p, "", fail("", fmt.Sprintf("plan exceeds %d bytes", maxPlanBytes))
	}
	top, err := decodeTop(data, "plan")
	if err != nil {
		return p, "", err
	}
	fields, _, err := objectFields(top, "")
	if err != nil {
		// Normalize top-level non-object errors to include plan path.
		if ve, ok := err.(*ValidationError); ok && ve.Path == "" {
			// Keep as is; path empty means document-level.
		}
		return p, "", err
	}
	allowed := map[string]bool{"version": true, "title": true, "objectives": true, "tasks": true}
	for k := range fields {
		if !allowed[k] {
			return p, "", fail(k, "unknown field")
		}
	}
	for _, k := range []string{"version", "title", "objectives", "tasks"} {
		if _, ok := fields[k]; !ok {
			return p, "", fail(k, "missing required field")
		}
	}
	ver, err := expectInt(fields["version"], "version")
	if err != nil {
		return p, "", err
	}
	if ver != 1 {
		return p, "", fail("version", "unsupported version")
	}
	p.Version = 1
	title, err := expectString(fields["title"], "title")
	if err != nil {
		return p, "", err
	}
	if strings.TrimSpace(title) == "" {
		return p, "", fail("title", "must be nonblank")
	}
	p.Title = title
	objRaw, err := arrayElements(fields["objectives"], "objectives")
	if err != nil {
		return p, "", err
	}
	if len(objRaw) == 0 {
		return p, "", fail("objectives", "must be nonempty")
	}
	for i, r := range objRaw {
		s, err := expectString(r, indexPath("objectives", i))
		if err != nil {
			return p, "", err
		}
		if strings.TrimSpace(s) == "" {
			return p, "", fail(indexPath("objectives", i), "must be nonblank")
		}
		p.Objectives = append(p.Objectives, s)
	}
	taskRaw, err := arrayElements(fields["tasks"], "tasks")
	if err != nil {
		return p, "", err
	}
	if len(taskRaw) == 0 {
		return p, "", fail("tasks", "must be nonempty")
	}
	if len(taskRaw) > maxTasks {
		return p, "", fail("tasks", fmt.Sprintf("must have at most %d entries", maxTasks))
	}
	seen := map[string]int{}
	for i, r := range taskRaw {
		tp := indexPath("tasks", i)
		t, err := parseTask(r, tp)
		if err != nil {
			return p, "", err
		}
		if prev, dup := seen[t.ID]; dup {
			return p, "", fail(tp+".id", fmt.Sprintf("duplicate task ID %q first seen at tasks[%d]", t.ID, prev))
		}
		seen[t.ID] = i
		p.Tasks = append(p.Tasks, t)
		p.TaskOrder = append(p.TaskOrder, t.ID)
	}
	// Dependency graph checks.
	ids := map[string]bool{}
	for _, id := range p.TaskOrder {
		ids[id] = true
	}
	for i, t := range p.Tasks {
		base := fmt.Sprintf("tasks[%d].depends_on", i)
		for j, d := range t.DependsOn {
			if !ids[d] {
				return p, "", fail(fmt.Sprintf("%s[%d]", base, j), fmt.Sprintf("unknown task ID %q", d))
			}
			if d == t.ID {
				return p, "", fail(fmt.Sprintf("%s[%d]", base, j), fmt.Sprintf("self-dependency forms cycle %q", t.ID))
			}
		}
	}
	if cycle := findCycle(p.Tasks); cycle != nil {
		// Report with the path of the first task in the cycle.
		idx := 0
		for i, t := range p.Tasks {
			if t.ID == cycle[0] {
				idx = i
				break
			}
		}
		quoted := make([]string, len(cycle))
		for i, id := range cycle {
			quoted[i] = fmt.Sprintf("%q", id)
		}
		return p, "", fail(fmt.Sprintf("tasks[%d].depends_on", idx), "dependency cycle "+strings.Join(quoted, " -> "))
	}
	// Per-task envelope budgets.
	for i, t := range p.Tasks {
		n, err := taskEnvelopeSize(p.Objectives, t)
		if err != nil {
			return p, "", fail(fmt.Sprintf("tasks[%d]", i), "cannot measure prompt envelope")
		}
		if n > maxTaskEnvelope {
			return p, "", fail(fmt.Sprintf("tasks[%d]", i), fmt.Sprintf("prompt envelope exceeds %d bytes", maxTaskEnvelope))
		}
	}
	return p, "", nil
}

func parseTask(raw json.RawMessage, path string) (Task, error) {
	var t Task
	fields, _, err := objectFields(raw, path)
	if err != nil {
		return t, err
	}
	allowed := map[string]bool{
		"id": true, "title": true, "instructions": true, "depends_on": true,
		"acceptance_criteria": true, "constraints": true, "commit_message": true, "verification": true,
	}
	for k := range fields {
		if !allowed[k] {
			return t, fail(joinPath(path, k), "unknown field")
		}
	}
	for _, k := range []string{"id", "title", "instructions", "depends_on", "acceptance_criteria", "constraints", "commit_message", "verification"} {
		if _, ok := fields[k]; !ok {
			return t, fail(joinPath(path, k), "missing required field")
		}
	}
	id, err := expectString(fields["id"], joinPath(path, "id"))
	if err != nil {
		return t, err
	}
	if !slugRe.MatchString(id) {
		return t, fail(joinPath(path, "id"), "must match ^[a-z][a-z0-9-]{0,62}$")
	}
	t.ID = id
	title, err := expectString(fields["title"], joinPath(path, "title"))
	if err != nil {
		return t, err
	}
	if strings.TrimSpace(title) == "" {
		return t, fail(joinPath(path, "title"), "must be nonblank")
	}
	t.Title = title
	instr, err := expectString(fields["instructions"], joinPath(path, "instructions"))
	if err != nil {
		return t, err
	}
	if strings.TrimSpace(instr) == "" {
		return t, fail(joinPath(path, "instructions"), "must be nonblank")
	}
	t.Instructions = instr
	depRaw, err := arrayElements(fields["depends_on"], joinPath(path, "depends_on"))
	if err != nil {
		return t, err
	}
	seenDep := map[string]bool{}
	for j, r := range depRaw {
		dp := fmt.Sprintf("%s.depends_on[%d]", path, j)
		s, err := expectString(r, dp)
		if err != nil {
			return t, err
		}
		if !slugRe.MatchString(s) {
			return t, fail(dp, "must match task ID grammar")
		}
		if seenDep[s] {
			return t, fail(dp, fmt.Sprintf("duplicate dependency %q", s))
		}
		seenDep[s] = true
		t.DependsOn = append(t.DependsOn, s)
	}
	if t.DependsOn == nil {
		t.DependsOn = []string{}
	}
	acRaw, err := arrayElements(fields["acceptance_criteria"], joinPath(path, "acceptance_criteria"))
	if err != nil {
		return t, err
	}
	if len(acRaw) == 0 {
		return t, fail(joinPath(path, "acceptance_criteria"), "must be nonempty")
	}
	seenAC := map[string]bool{}
	for j, r := range acRaw {
		ap := fmt.Sprintf("%s.acceptance_criteria[%d]", path, j)
		s, err := expectString(r, ap)
		if err != nil {
			return t, err
		}
		if strings.TrimSpace(s) == "" {
			return t, fail(ap, "must be nonblank")
		}
		if seenAC[s] {
			return t, fail(ap, "duplicate acceptance criterion")
		}
		seenAC[s] = true
		t.AcceptanceCriteria = append(t.AcceptanceCriteria, s)
	}
	conRaw, err := arrayElements(fields["constraints"], joinPath(path, "constraints"))
	if err != nil {
		return t, err
	}
	for j, r := range conRaw {
		cp := fmt.Sprintf("%s.constraints[%d]", path, j)
		s, err := expectString(r, cp)
		if err != nil {
			return t, err
		}
		if strings.TrimSpace(s) == "" {
			return t, fail(cp, "must be nonblank")
		}
		t.Constraints = append(t.Constraints, s)
	}
	if t.Constraints == nil {
		t.Constraints = []string{}
	}
	cm, err := expectString(fields["commit_message"], joinPath(path, "commit_message"))
	if err != nil {
		return t, err
	}
	if strings.Contains(cm, "\n") || strings.Contains(cm, "\r") {
		return t, fail(joinPath(path, "commit_message"), "must be a single line")
	}
	if strings.TrimSpace(cm) == "" {
		return t, fail(joinPath(path, "commit_message"), "must be nonblank")
	}
	if !convRe.MatchString(strings.TrimSpace(cm)) {
		return t, fail(joinPath(path, "commit_message"), "must be a Conventional Commits subject")
	}
	t.CommitMessage = cm
	gRaw, err := arrayElements(fields["verification"], joinPath(path, "verification"))
	if err != nil {
		return t, err
	}
	if len(gRaw) < minGatePerTask || len(gRaw) > maxGatePerTask {
		return t, fail(joinPath(path, "verification"), fmt.Sprintf("must have %d-%d commands", minGatePerTask, maxGatePerTask))
	}
	seenGate := map[string]bool{}
	for j, r := range gRaw {
		gp := fmt.Sprintf("%s.verification[%d]", path, j)
		g, err := parseGate(r, gp)
		if err != nil {
			return t, err
		}
		if seenGate[g.Name] {
			return t, fail(gp+".name", fmt.Sprintf("duplicate verification name %q", g.Name))
		}
		seenGate[g.Name] = true
		t.Verification = append(t.Verification, g)
	}
	return t, nil
}

func parseGate(raw json.RawMessage, path string) (Gate, error) {
	var g Gate
	fields, _, err := objectFields(raw, path)
	if err != nil {
		return g, err
	}
	allowed := map[string]bool{"name": true, "argv": true, "cwd": true, "timeout": true}
	for k := range fields {
		if !allowed[k] {
			return g, fail(joinPath(path, k), "unknown field")
		}
	}
	for _, k := range []string{"name", "argv"} {
		if _, ok := fields[k]; !ok {
			return g, fail(joinPath(path, k), "missing required field")
		}
	}
	name, err := expectString(fields["name"], joinPath(path, "name"))
	if err != nil {
		return g, err
	}
	if !slugRe.MatchString(name) {
		return g, fail(joinPath(path, "name"), "must match ^[a-z][a-z0-9-]{0,62}$")
	}
	g.Name = name
	argvRaw, err := arrayElements(fields["argv"], joinPath(path, "argv"))
	if err != nil {
		return g, err
	}
	if len(argvRaw) == 0 {
		return g, fail(joinPath(path, "argv"), "must be nonempty")
	}
	for j, r := range argvRaw {
		ap := fmt.Sprintf("%s.argv[%d]", path, j)
		s, err := expectString(r, ap)
		if err != nil {
			return g, err
		}
		if j == 0 && s == "" {
			return g, fail(ap, "executable must be nonempty")
		}
		g.Argv = append(g.Argv, s)
	}
	if cwdRaw, ok := fields["cwd"]; ok {
		cwd, err := expectString(cwdRaw, joinPath(path, "cwd"))
		if err != nil {
			return g, err
		}
		if err := checkGateCwd(cwd); err != nil {
			return g, fail(joinPath(path, "cwd"), err.Error())
		}
		g.Cwd = cwd
	} else {
		g.Cwd = "."
	}
	if tRaw, ok := fields["timeout"]; ok {
		ts, err := expectString(tRaw, joinPath(path, "timeout"))
		if err != nil {
			return g, err
		}
		d, err := time.ParseDuration(ts)
		if err != nil || d <= 0 {
			return g, fail(joinPath(path, "timeout"), "must be a positive Go duration")
		}
		g.Timeout = d
		g.HasTime = true
	}
	return g, nil
}

// checkGateCwd validates only the relative path shape here.
func checkGateCwd(cwd string) error {
	if cwd == "" {
		return fmt.Errorf("must be a relative slash-separated path")
	}
	if strings.Contains(cwd, "\x00") {
		return fmt.Errorf("must not contain NUL")
	}
	if strings.Contains(cwd, "\\") {
		return fmt.Errorf("must use slash separators")
	}
	if cwd == "." {
		return nil
	}
	if strings.HasPrefix(cwd, "/") {
		return fmt.Errorf("must be relative")
	}
	if strings.HasPrefix(cwd, "./") || strings.HasSuffix(cwd, "/.") {
		return fmt.Errorf("must be a clean relative path")
	}
	parts := strings.Split(cwd, "/")
	for _, p := range parts {
		if p == "" {
			return fmt.Errorf("must not contain empty segments")
		}
		if p == "." || p == ".." {
			return fmt.Errorf("must not contain dot segments")
		}
	}
	return nil
}

// findCycle returns one cycle as IDs in order with the start repeated at the end.
func findCycle(tasks []Task) []string {
	index := map[string]int{}
	for i, t := range tasks {
		index[t.ID] = i
	}
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := map[string]int{}
	var stack []string
	var cycle []string
	var visit func(id string) bool
	visit = func(id string) bool {
		color[id] = gray
		stack = append(stack, id)
		ti := index[id]
		for _, dep := range tasks[ti].DependsOn {
			if color[dep] == gray {
				// Extract cycle from stack.
				start := 0
				for i, s := range stack {
					if s == dep {
						start = i
						break
					}
				}
				cycle = append(append([]string{}, stack[start:]...), dep)
				return true
			}
			if color[dep] == white {
				if visit(dep) {
					return true
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[id] = black
		return false
	}
	for _, t := range tasks {
		if color[t.ID] == white {
			if visit(t.ID) {
				return cycle
			}
		}
	}
	return nil
}

// taskEnvelopeSize measures the minimum prompt envelope for one task.
func taskEnvelopeSize(objectives []string, t Task) (int, error) {
	doc := map[string]any{
		"objectives":          objectives,
		"id":                  t.ID,
		"title":               t.Title,
		"instructions":        t.Instructions,
		"depends_on":          t.DependsOn,
		"acceptance_criteria": t.AcceptanceCriteria,
		"constraints":         t.Constraints,
		"commit_message":      t.CommitMessage,
		"verification":        t.Verification,
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return 0, err
	}
	return len(b), nil
}
