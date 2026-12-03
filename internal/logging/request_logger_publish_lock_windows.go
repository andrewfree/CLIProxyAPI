package logging

import (
	"os"

	"golang.org/x/sys/windows"
)

func lockRequestLogStage(file *os.File) error {
	var offset windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
}

// Go cannot flush directory handles on Windows. The staged file itself is synced before linking.
func syncRequestLogDirectory(string) error { return nil }
