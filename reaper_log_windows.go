//go:build windows

package container

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// reaperDefaultLogPath returns <LocalAppData>/containergo/reaper.log with the
// same current-user-only directory protection copy staging and the name lock
// use.
func reaperDefaultLogPath() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate per-user cache: %w", err)
	}
	root := filepath.Join(base, "containergo")
	if err := ensureWindowsPrivateDir(root, true); err != nil {
		return "", fmt.Errorf("create private cache directory %q: %w", root, err)
	}
	return filepath.Join(root, reaperLogFileName), nil
}

// openReaperLogFile opens path for appending under the caller's file lock. A
// missing file is created with a protected DACL limited to the current logon;
// an existing file is validated as-is and rejected unless it is already a
// regular current-user private file. The caller seeks to the end before each
// write because this handle is not in append mode.
func openReaperLogFile(path string) (*os.File, error) {
	f, err := openExistingReaperLogFile(path)
	if err == nil {
		return f, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	f, err = createWindowsPrivateFileHandle(path, windows.GENERIC_READ|windows.GENERIC_WRITE)
	if err != nil {
		if os.IsExist(err) {
			return openExistingReaperLogFile(path)
		}
		return nil, err
	}
	if err := hardenWindowsPrivateFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := verifyWindowsPrivateFileHandle(f, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func openExistingReaperLogFile(path string) (*os.File, error) {
	f, err := openWindowsPrivateFileHandle(path, windows.GENERIC_READ|windows.GENERIC_WRITE)
	if err != nil {
		return nil, err
	}
	if err := verifyWindowsPrivateFileHandle(f, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// lockReaperLogFile takes an exclusive advisory lock for the size check,
// truncation, and append under the lock. Acquisition is bounded so a wedged
// holder cannot stall the reaper.
func lockReaperLogFile(f *os.File) (func(), error) {
	deadline := time.Now().Add(reaperLogLockTimeout)
	for {
		locked, err := tryAcquireWindowsFileLock(f)
		if err != nil {
			return nil, err
		}
		if locked {
			return func() { _ = releaseWindowsFileLock(f) }, nil
		}
		if !time.Now().Before(deadline) {
			return nil, errors.New("reaper log is locked")
		}
		time.Sleep(reaperLogLockRetry)
	}
}
