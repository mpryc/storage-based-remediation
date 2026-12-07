package hostlock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAcquireConflictAndRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sbr-executor.lock")
	first, err := AcquireAt(path, unix.Flock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireAt(path, unix.Flock); !errors.Is(err, ErrConflict) {
		t.Fatalf("second acquire error = %v, want ErrConflict", err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file was removed: %v", err)
	}
	second, err := AcquireAt(path, unix.Flock)
	if err != nil {
		t.Fatalf("reacquire error = %v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file was removed after reacquire: %v", err)
	}
}

func TestUnsupportedFilesystem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sbr-executor.lock")
	unsupported := func(int, int) error { return unix.EOPNOTSUPP }
	if _, err := AcquireAt(path, unsupported); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("error = %v, want ErrUnsupported", err)
	}
}

func TestReleaseIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sbr-executor.lock")
	lock, err := AcquireAt(path, unix.Flock)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("second release error = %v", err)
	}
}
