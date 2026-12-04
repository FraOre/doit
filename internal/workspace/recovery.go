package workspace

import (
	"fmt"
	"os"
	"path/filepath"
)

// CheckRecoveredApprovedTip inspects the anchored files-format ref without
// launching a process. It is called under the state-root writer lock.
func CheckRecoveredApprovedTip(runDir, sourceRoot, expected string) error {
	if err := checkCommitID(expected); err != nil {
		return err
	}
	canon, err := canonicalize(runDir)
	if err != nil {
		return err
	}
	if canon != runDir {
		return fmt.Errorf("workspace: recovered run path contains a redirect")
	}
	runID, err := os.Lstat(runDir)
	if err != nil || !runID.IsDir() {
		return fmt.Errorf("workspace: recovered run directory is unavailable")
	}
	storePath := filepath.Join(runDir, storeDirName)
	storeID, err := os.Lstat(storePath)
	if err != nil || !storeID.IsDir() {
		return fmt.Errorf("workspace: recovered private store is unavailable")
	}
	store := &Store{runDir: runDir, runID: runID, sourceRoot: sourceRoot, storePath: storePath, storeID: storeID}
	return store.CheckApprovedTip(expected)
}
