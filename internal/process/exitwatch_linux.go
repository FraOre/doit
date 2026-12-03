//go:build linux

package process

import (
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// Linux exit observation uses pidfd_open plus ppoll. The stdlib syscall
// package wraps neither on this platform, so this file issues them
// directly. Numbers are stable kernel ABI, verified against
// arch/x86/entry/syscalls/syscall_64.tbl (pidfd_open 434, ppoll 271;
// trap 424 is pidfd_send_signal and trap 293 is statx) and
// include/uapi/asm-generic/unistd.h (arm64: pidfd_open 434, ppoll 73;
// arm64 has no poll(2)).
const (
	pollfdBytes = 8 // sizeof(struct pollfd): int32 fd, int16 events, int16 revents
	pollinMask  = 1 // POLLIN
)

func pidfdOpenTrap() (uintptr, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return 434, true // __NR_pidfd_open (424 is pidfd_send_signal)
	case "arm64":
		return 434, true // __NR_pidfd_open
	default:
		return 0, false
	}
}

func ppollTrap() (uintptr, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return 271, true // __NR_ppoll
	case "arm64":
		return 73, true // __NR_ppoll
	default:
		return 0, false
	}
}

// pidfdExitWatch observes leader exit via pidfd without reaping the
// child, so the unreaped leader keeps pinning the group identity.
type pidfdExitWatch struct {
	fd int
}

// newExitWatch opens a pidfd for pid. If the leader already exited, the
// open still succeeds on the zombie and the first poll returns at once;
// a missing PID (ESRCH) means the leader already exited, which counts as
// observed at registration while the zombie still pins the PID.
func newExitWatch(pid int) (exitWatch, bool, error) {
	openTrap, ok := pidfdOpenTrap()
	if !ok {
		return nil, false, syscall.ENOSYS
	}
	r1, _, errno := syscall.Syscall(openTrap, uintptr(pid), 0, 0)
	if errno != 0 {
		if errno == syscall.ESRCH {
			return nil, true, nil
		}
		return nil, false, errno
	}
	return &pidfdExitWatch{fd: int(r1)}, false, nil
}

// exited reports whether the leader has exited, waiting up to timeout.
func (w *pidfdExitWatch) exited(timeout time.Duration) bool {
	pollTrap, ok := ppollTrap()
	if !ok {
		return false
	}
	var pfd [pollfdBytes]byte
	// Little-endian both supported arches: fd, events, revents.
	pfd[0] = byte(w.fd)
	pfd[1] = byte(w.fd >> 8)
	pfd[2] = byte(w.fd >> 16)
	pfd[3] = byte(w.fd >> 24)
	pfd[4] = pollinMask
	ms := timeout.Milliseconds()
	var ts [16]byte // struct timespec { tv_sec, tv_nsec }, both 64-bit
	if ms > 0 {
		sec := ms / 1000
		nsec := (ms % 1000) * 1000000
		for i := 0; i < 8; i++ {
			ts[i] = byte(sec >> (8 * i))
			ts[8+i] = byte(nsec >> (8 * i))
		}
	}
	var tsPtr uintptr
	if ms > 0 {
		tsPtr = uintptr(unsafe.Pointer(&ts[0]))
	}
	r1, _, errno := syscall.Syscall6(pollTrap,
		uintptr(unsafe.Pointer(&pfd[0])), 1, tsPtr, 0, 0, 0)
	if errno != 0 {
		return false
	}
	// r1 counts fds with nonzero revents; the revents short sits last.
	return r1 > 0 && (pfd[6] != 0 || pfd[7] != 0)
}

func (w *pidfdExitWatch) close() {
	syscall.Close(w.fd)
}
