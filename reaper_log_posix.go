//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package container

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// reaperDefaultLogPath returns <UserCacheDir>/containergo/reaper.log. The
// cache root is validated as a private user-owned directory with the helper
// copy staging and the name lock already use.
func reaperDefaultLogPath() (string, error) {
	root, err := ensureContainergoCacheRoot(nil)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, reaperLogFileName), nil
}

// openReaperLogFile opens path for appending and accepts only a regular file
// owned by this user with mode 0600. O_NOFOLLOW and O_NONBLOCK keep a
// substituted symlink or FIFO from being followed or blocking the reaper.
func openReaperLogFile(path string) (*os.File, error) {
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("reaper log %s is not a regular file", path)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("stat reaper log %s: %w", path, statErr)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, reaperLogFilePerm)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat open reaper log %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("reaper log %s is not a regular file", path)
	}
	if info.Mode().Perm() != reaperLogFilePerm {
		_ = f.Close()
		return nil, fmt.Errorf("reaper log %s has permissions %04o, want %04o", path, info.Mode().Perm(), reaperLogFilePerm)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		_ = f.Close()
		return nil, fmt.Errorf("reaper log %s is not owned by the current user", path)
	}
	return f, nil
}

// lockReaperLogFile takes an exclusive advisory lock for the size check,
// truncation, and write. Acquisition is bounded so a wedged holder cannot
// stall the reaper; the caller drops the report on timeout.
func lockReaperLogFile(f *os.File) (func(), error) {
	deadline := time.Now().Add(reaperLogLockTimeout)
	for {
		err := flockFile(int(f.Fd()), lockExclusiveNonBlocking)
		if err == nil {
			return func() { _ = flockFile(int(f.Fd()), lockUnlock) }, nil
		}
		if !lockWouldBlock(err) {
			return nil, err
		}
		if !time.Now().Before(deadline) {
			return nil, errors.New("reaper log is locked")
		}
		time.Sleep(reaperLogLockRetry)
	}
}
