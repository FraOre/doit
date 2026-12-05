//go:build darwin || linux

package process

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// setGroupAttr places the child in its own process group so the runner
// owns exactly that group and can signal it without touching others.
func setGroupAttr(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// signalTerm asks every member of the owned group to terminate.
// It must only be called while the leader is unreaped, which pins the
// group identity and keeps the signal from reaching anyone else.
func signalTerm(pgid int) bool {
	return signalGroup(pgid, syscall.SIGTERM)
}

// signalKill forcibly stops every member of the owned group.
// Same ownership requirement as signalTerm.
func signalKill(pgid int) bool {
	return signalGroup(pgid, syscall.SIGKILL)
}

// signalGroup signals only the owned group. pgid always equals the pid
// of the child this runner started, so a negative target cannot reach
// foreign processes. ESRCH (group already gone) reports false.
func signalGroup(pgid int, sig syscall.Signal) bool {
	if pgid <= 0 {
		return false
	}
	if err := syscall.Kill(-pgid, sig); err != nil {
		return false
	}
	return true
}

// probeGroup checks the owned group with signal zero. ESRCH is the only
// outcome that establishes absence.
func probeGroup(pgid int) string {
	if pgid <= 0 {
		return "invalid process group"
	}
	switch err := syscall.Kill(-pgid, 0); err {
	case nil:
		return "present"
	case syscall.ESRCH:
		return groupAbsent
	default:
		return fmt.Sprintf("unverifiable (%v)", err)
	}
}

// exitSignal names the signal that ended the leader, if any.
func exitSignal(ps *os.ProcessState) (string, bool) {
	if ps == nil || ps.Success() {
		return "", false
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String(), true
	}
	return "", false
}
