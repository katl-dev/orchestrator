// Package filelock acquires exclusive locks on persistent files.
package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// ErrHeld indicates that another process or file descriptor holds the lock.
var ErrHeld = errors.New("file lock is held")

// Acquire takes a non-blocking exclusive lock. Closing the returned file
// releases the lock. Leave the file in place so contenders use the same inode,
// including after a crash.
func Acquire(path string) (*os.File, error) {
	return acquire(path, unix.Flock)
}

func acquire(path string, flock func(int, int) error) (*os.File, error) {
	// os.OpenFile sets close-on-exec, so a child cannot hold the lock.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, heldError{err}
		}
		return nil, &os.PathError{Op: "flock", Path: path, Err: err}
	}
	return f, nil
}

// heldError adds ErrHeld matching while preserving the errno's text for callers.
type heldError struct{ error }

func (err heldError) Is(target error) bool { return target == ErrHeld }
func (err heldError) Unwrap() error        { return err.error }
