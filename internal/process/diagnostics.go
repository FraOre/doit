package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	groupSnapshotTimeout = 200 * time.Millisecond
	groupSnapshotWait    = 50 * time.Millisecond
	groupSnapshotBytes   = 256 << 10
	groupSnapshotMembers = 4
)

func (check groupCheck) diagnostics(pgid int) string {
	probe := check.lastProbe
	switch {
	case probe == "":
		probe = "not attempted"
	case probe == groupAbsent && !check.confirmed:
		probe += " after deadline"
	}
	return "; final group probe: " + probe + "; group snapshot: " + snapshotGroup(pgid)
}

func snapshotGroup(pgid int) string {
	if pgid <= 0 || (runtime.GOOS != "darwin" && runtime.GOOS != "linux") {
		return "unavailable"
	}
	// This fixed system utility has its own budget and is never part of
	// the managed group. Cancellation can only stop this diagnostic child.
	// comm provides the executable name without command-line arguments.
	ctx, cancel := context.WithTimeout(context.Background(), groupSnapshotTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-A", "-ww", "-o", "pgid=,pid=,ppid=,stat=,lstart=,comm=")
	cmd.Env = []string{"LC_ALL=C", "TZ=UTC0"}
	cmd.WaitDelay = groupSnapshotWait
	var output processTable
	cmd.Stdout = &output
	err := cmd.Run()
	switch {
	case ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay):
		return "timed out"
	case output.limitReached:
		return "output limit reached"
	case err != nil:
		return "unavailable"
	}
	return formatGroupMembers(output.data.String(), pgid)
}

type processTable struct {
	data         bytes.Buffer
	limitReached bool
}

func (p *processTable) Write(chunk []byte) (int, error) {
	if len(chunk) > groupSnapshotBytes-p.data.Len() {
		p.limitReached = true
		return 0, errors.New("process table exceeded output limit")
	}
	return p.data.Write(chunk)
}

func formatGroupMembers(table string, pgid int) string {
	group := strconv.Itoa(pgid)
	var members []string
	for line := range strings.SplitSeq(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[0] != group {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[1])
		ppid, ppidErr := strconv.Atoi(fields[2])
		state := fields[3]
		start, startErr := time.Parse(time.ANSIC, strings.Join(fields[4:9], " "))
		if pidErr != nil || pid <= 0 || ppidErr != nil || ppid < 0 || len(state) > 8 || startErr != nil {
			continue
		}
		if len(members) == groupSnapshotMembers {
			return strings.Join(members, ", ") + ", more members omitted"
		}
		name := filepath.Base(strings.Join(fields[9:], " "))
		// Cap the input before quoting so all entries fit in the
		// controller's durable cleanup detail even with escaped bytes.
		if len(name) > 32 {
			name = name[:29] + "..."
		}
		members = append(members, fmt.Sprintf("pid=%d ppid=%d state=%s start=%s exe=%q",
			pid, ppid, state, start.Format(time.RFC3339), name))
	}
	if len(members) == 0 {
		return "no members observed"
	}
	return strings.Join(members, ", ")
}
