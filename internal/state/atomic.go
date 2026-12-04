// Atomic durable writes for package state.

package state

import (
	"fmt"
	"os"
)

// FileHooks injects failures at each durability step. A nil function selects
// the real behavior. Tests use hooks to prove that an interrupted temporary
// write, a failed sync or rename, and a failed parent directory sync can
// never authorize execution.
type FileHooks struct {
	SyncFile func(*os.File) error
	Rename   func(oldpath, newpath string) error
	SyncDir  func(*os.File) error
}

func defaultHooks() FileHooks {
	return FileHooks{
		SyncFile: (*os.File).Sync,
		Rename:   os.Rename,
		SyncDir:  (*os.File).Sync,
	}
}

func (h FileHooks) withDefaults() FileHooks {
	d := defaultHooks()
	if h.SyncFile == nil {
		h.SyncFile = d.SyncFile
	}
	if h.Rename == nil {
		h.Rename = d.Rename
	}
	if h.SyncDir == nil {
		h.SyncDir = d.SyncDir
	}
	return h
}

// syncDir flushes one directory's entries so newly created names are
// durable. It uses the injected SyncDir hook so tests can fail and spy on
// every required synchronization.
func syncDir(path string, hooks FileHooks) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("state: cannot open directory for sync: %w", err)
	}
	return syncAndCloseDir(f, hooks)
}

func syncAndCloseDir(f *os.File, hooks FileHooks) error {
	syncErr := hooks.withDefaults().SyncDir(f)
	closeErr := f.Close()
	if syncErr != nil {
		return fmt.Errorf("state: cannot sync directory: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("state: cannot close directory: %w", closeErr)
	}
	return nil
}

// writeFileDurable writes data to target atomically: a temporary file in
// the destination directory is written, synced, closed and renamed over
// the target, then the parent directory is synced. Failures are surfaced at each
// step. After a successful rename the new content may already be visible,
// so a directory-sync failure wraps ErrMaybeVisible and the caller must
// reconcile before treating the operation as durable or launching work.
// Readers always observe a complete old or new file.
func writeFileDurable(dir, target string, data []byte, hooks FileHooks) error {
	h := hooks.withDefaults()
	tmp, err := os.CreateTemp(dir, ".tmp-*.json")
	if err != nil {
		return fmt.Errorf("state: cannot create temporary file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("state: cannot write temporary file: %w", err)
	}
	if err := h.SyncFile(tmp); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("state: cannot sync temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("state: cannot close temporary file: %w", err)
	}
	if err := h.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("state: cannot install file: %w", err)
	}
	dirF, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("state: cannot open parent directory: %v: %w", err, ErrMaybeVisible)
	}
	syncErr := h.SyncDir(dirF)
	closeErr := dirF.Close()
	if syncErr != nil {
		return fmt.Errorf("state: cannot sync parent directory: %v: %w", syncErr, ErrMaybeVisible)
	}
	if closeErr != nil {
		return fmt.Errorf("state: cannot close parent directory: %v: %w", closeErr, ErrMaybeVisible)
	}
	return nil
}
