//go:build !darwin && !linux

package process

import (
	"errors"
	"os"
	"os/exec"
)

// The runner targets Darwin and Linux. Elsewhere group ownership cannot
// be established, so signalling is refused and every group reads as
// alive to force an explicit uncertain outcome.
func setGroupAttr(cmd *exec.Cmd) {}

func signalTerm(pgid int) bool { return false }

func signalKill(pgid int) bool { return false }

func groupAlive(pgid int) bool { return true }

func exitSignal(ps *os.ProcessState) (string, bool) { return "", false }

// Exit observation without reaping is only implemented on Darwin and
// Linux. Without it the group identity cannot be preserved, so the
// driver treats every invocation as unverified and fences.
func newExitWatch(pid int) (exitWatch, bool, error) {
	return nil, false, errors.New("process: exit observation unsupported")
}
