//go:build !darwin && !linux

package state

import (
	"fmt"
	"os"
)

func tryLockExclusive(f *os.File) error {
	return fmt.Errorf("state: advisory locking requires darwin or linux")
}

func unlockExclusive(f *os.File) error {
	return nil
}
