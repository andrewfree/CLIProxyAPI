package logging

import (
	"os"

	"golang.org/x/sys/windows"
)

func openRequestLogStageLock(name string) (*os.File, error) {
	nameUTF16, errName := windows.UTF16PtrFromString(name)
	if errName != nil {
		return nil, errName
	}
	// The writer renames this file while retaining the lock on its handle.
	handle, errOpen := windows.CreateFile(nameUTF16, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if errOpen != nil {
		return nil, errOpen
	}
	return os.NewFile(uintptr(handle), name), nil
}

func lockRequestLogStage(file *os.File) error {
	var offset windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
}

// Go cannot flush directory handles on Windows. The staged file itself is synced before linking.
func syncRequestLogDirectory(string) error { return nil }
