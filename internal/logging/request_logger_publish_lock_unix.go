//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package logging

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func openRequestLogStageLock(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
}

func lockRequestLogStage(file *os.File) error {
	for {
		errLock := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(errLock, unix.EINTR) {
			return errLock
		}
	}
}

func syncRequestLogDirectory(path string) error {
	dir, errOpen := os.Open(path)
	if errOpen != nil {
		return errOpen
	}
	return errors.Join(dir.Sync(), dir.Close())
}
