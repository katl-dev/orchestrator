package apitransport

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const unixAddressPrefix = "unix:"

// IsUnixAddress reports whether address names a Unix socket rather than TCP.
func IsUnixAddress(address string) bool {
	return strings.HasPrefix(address, unixAddressPrefix)
}

func unixSocketPath(address string) (string, error) {
	path, ok := strings.CutPrefix(address, unixAddressPrefix)
	if !ok {
		return "", nil
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("API address %q requires an absolute Unix socket path", address)
	}
	return path, nil
}

// ListenerAddress returns the bound address in the form Listen and Dial accept.
func ListenerAddress(l net.Listener) string {
	addr := l.Addr()
	if addr.Network() == "unix" {
		return unixAddressPrefix + addr.String()
	}
	return addr.String()
}

// Listen binds the API to a Unix socket or a TCP address.
func Listen(address string) (net.Listener, error) {
	path, err := unixSocketPath(address)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return net.Listen("tcp", address)
	}
	return listenUnix(path)
}

func listenUnix(path string) (net.Listener, error) {
	dir, _ := filepath.Split(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	info, err := parent.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("cannot use Unix socket directory %q with mode %04o, it must be private", dir, info.Mode().Perm())
	}
	// Hold the directory lock through bind so simultaneous starts cannot both
	// clear a stale socket. Closing parent releases it.
	if err := unix.Flock(int(parent.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock Unix socket directory %q: %w", dir, err)
	}
	if err := clearStaleSocket(path); err != nil {
		return nil, err
	}
	return net.Listen("unix", path)
}

func clearStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("cannot bind Unix socket at %q, the existing file is not a socket", path)
	}
	// Detect a repeat by connecting. A live listener keeps its socket.
	// Only a refused connection identifies a socket left by a dead process.
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("another listener is using Unix socket %q", path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if !errors.Is(err, unix.ECONNREFUSED) {
		return fmt.Errorf("probe Unix socket %q: %w", path, err)
	}
	return os.Remove(path)
}
