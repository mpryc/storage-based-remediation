// Package hostlock serializes control of the local host watchdog and journal.
//
// Exactly one process may control the watchdog and write the journal. The
// lock is a non-blocking exclusive flock on a file that is separate from the
// atomically replaced journal and is never removed while a process may hold
// it.
package hostlock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const (
	// StateRoot is the node-local state directory shared with the journal.
	StateRoot = "/var/lib/medik8s/state"
	// Path is the host lock file. It is deliberately not the journal path.
	Path = StateRoot + "/sbr-executor.lock"
)

var (
	// ErrConflict means another process holds the host lock.
	ErrConflict = errors.New("host lock is held by another process")
	// ErrUnsupported means the filesystem does not support advisory locks.
	ErrUnsupported = errors.New("host lock is not supported by the filesystem")
)

// Lock is a held host lock. Release unlocks and closes the descriptor but
// never removes the lock file.
type Lock struct {
	file *os.File
}

// Acquire takes the production host lock at Path.
func Acquire() (*Lock, error) {
	return AcquireAt(Path, unix.Flock)
}

// AcquireAt takes a non-blocking exclusive lock at path. flockFn is injected
// so tests can simulate unsupported filesystems.
func AcquireAt(path string, flockFn func(int, int) error) (*Lock, error) {
	if err := ensureStateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open host lock %s: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	if err := flockFn(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		switch {
		case errors.Is(err, unix.EWOULDBLOCK), errors.Is(err, unix.EAGAIN):
			return nil, ErrConflict
		case errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOSYS):
			return nil, ErrUnsupported
		default:
			return nil, fmt.Errorf("lock host lock %s: %w", path, err)
		}
	}
	return &Lock{file: file}, nil
}

// Release unlocks the file and closes the descriptor. It never unlinks the
// lock file: a later process must be able to lock the same inode.
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	var unlockErr error
	if fd := int(l.file.Fd()); fd >= 0 {
		if err := unix.Flock(fd, unix.LOCK_UN); err != nil {
			unlockErr = fmt.Errorf("unlock host lock: %w", err)
		}
	}
	closeErr := l.file.Close()
	l.file = nil
	return errors.Join(unlockErr, closeErr)
}

func ensureStateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create host state directory %s: %w", dir, err)
	}
	return nil
}
