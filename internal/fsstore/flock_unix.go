//go:build unix

package fsstore

import (
	"errors"
	"os"
	"syscall"
)

func flockLock(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func flockUnlock(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func isDirSyncUnsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL)
}
