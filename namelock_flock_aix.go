//go:build aix

package container

import (
	"errors"
	"io"

	"golang.org/x/sys/unix"
)

// AIX has no flock(2). This build-only target uses a non-blocking POSIX record
// lock (fcntl F_SETLK) so the package builds and vets on aix/ppc64; AIX is not
// a runtime-supported target. The record lock is not equivalent to flock:
// locks belong to the process, so two descriptors in the same process can both
// acquire the lock, and closing or unlocking any descriptor for the file
// releases every lock the process holds on it. In-process exclusion and the
// lock-lifetime guarantees of the other Unix targets therefore do not hold.
const (
	lockExclusiveNonBlocking = int(unix.F_WRLCK)
	lockUnlock               = int(unix.F_UNLCK)
)

func flockFile(fd, how int) error {
	return unix.FcntlFlock(uintptr(fd), unix.F_SETLK, &unix.Flock_t{
		Type:   int16(how),
		Whence: int16(io.SeekStart),
	})
}

func lockWouldBlock(err error) bool {
	return errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES)
}
