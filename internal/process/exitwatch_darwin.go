//go:build darwin

package process

import (
	"syscall"
	"time"
)

// kqueueExitWatch observes leader exit via kqueue without reaping the
// child, so the unreaped leader keeps pinning the group identity.
type kqueueExitWatch struct {
	kq int
}

// newExitWatch registers process-exit notification for pid. If the leader
// already exited, kqueue refuses the zombie and the exit counts as
// observed at registration; the zombie still pins the PID until reap.
func newExitWatch(pid int) (exitWatch, bool, error) {
	kq, err := syscall.Kqueue()
	if err != nil {
		return nil, false, err
	}
	ev := syscall.Kevent_t{
		Ident:  uint64(pid),
		Filter: syscall.EVFILT_PROC,
		Flags:  syscall.EV_ADD | syscall.EV_ENABLE | syscall.EV_ONESHOT,
		Fflags: syscall.NOTE_EXIT,
	}
	if _, err := syscall.Kevent(kq, []syscall.Kevent_t{ev}, nil, nil); err != nil {
		syscall.Close(kq)
		if err == syscall.ESRCH {
			return nil, true, nil
		}
		return nil, false, err
	}
	return &kqueueExitWatch{kq: kq}, false, nil
}

// exited reports whether the leader has exited, waiting up to timeout.
func (w *kqueueExitWatch) exited(timeout time.Duration) bool {
	events := make([]syscall.Kevent_t, 1)
	ts := syscall.NsecToTimespec(timeout.Nanoseconds())
	n, err := syscall.Kevent(w.kq, nil, events, &ts)
	return err == nil && n > 0
}

func (w *kqueueExitWatch) close() {
	syscall.Close(w.kq)
}
