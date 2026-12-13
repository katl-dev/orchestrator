package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAcquireContentionAndRelease(t *testing.T) {
	// Reject locking by file presence or replacing the file after release.
	path := filepath.Join(t.TempDir(), "lock")
	first, err := Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	info, err := first.Stat()
	if err != nil {
		t.Fatal(err)
	}
	contender, err := Acquire(path)
	if contender != nil {
		_ = contender.Close()
		t.Fatal("second acquire returned a file while the lock was held")
	}
	if !errors.Is(err, ErrHeld) || !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("second acquire = %v, want ErrHeld and EWOULDBLOCK", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(path); err != nil || !os.SameFile(info, after) {
		t.Fatalf("lock file after close = %v, %v, want the original inode", after, err)
	}
	next, err := Acquire(path)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	defer func() { _ = next.Close() }()
}

func TestAcquireReportsFlockFailure(t *testing.T) {
	// Reject treating every flock failure as contention.
	path := filepath.Join(t.TempDir(), "lock")
	_, err := acquire(path, func(int, int) error { return unix.ENOLCK })
	if !errors.Is(err, unix.ENOLCK) || errors.Is(err, ErrHeld) {
		t.Fatalf("acquire = %v, want ENOLCK without ErrHeld", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "flock" || pathErr.Path != path {
		t.Fatalf("acquire = %v, want a flock PathError for %s", err, path)
	}
}

func TestAcquireClosesDescriptorOnFailure(t *testing.T) {
	// Reject leaking the descriptor when flock fails. Run serially so another
	// test cannot open a file and reuse the descriptor before the check.
	path := filepath.Join(t.TempDir(), "lock")
	fd := -1
	_, err := acquire(path, func(lockFD, _ int) error {
		fd = lockFD
		return unix.ENOLCK
	})
	if fd < 0 || !errors.Is(err, unix.ENOLCK) {
		t.Fatalf("acquire used descriptor %d and returned %v, want a flock failure", fd, err)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("F_GETFD after failed acquire = %v, want EBADF", err)
	}
}
