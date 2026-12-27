package apitransport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListenerAddress(t *testing.T) {
	t.Run("Unix", func(t *testing.T) {
		address := "unix:" + filepath.Join(t.TempDir(), "runtime", "api.sock")
		listener, err := Listen(address)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		if got := ListenerAddress(listener); got != address {
			t.Errorf("ListenerAddress = %q, want %q", got, address)
		}
	})
	t.Run("TCP", func(t *testing.T) {
		listener, err := Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		if got, want := ListenerAddress(listener), listener.Addr().String(); got != want {
			t.Errorf("ListenerAddress = %q, want %q", got, want)
		}
	})
}

// Listening must create a private parent, and must leave an existing
// accessible directory and regular file alone.
func TestListenUnixSocketPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime")
	path := filepath.Join(dir, "api.sock")
	address := "unix:" + path
	listener, err := Listen(address)
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Fatalf("socket parent mode = %04o, want 0700", mode)
	}
	if err := os.Chmod(dir, 0o710); err != nil {
		t.Fatal(err)
	}
	if listener, err := Listen(address); err == nil {
		_ = listener.Close()
		t.Fatal("Listen accepted a directory with group search permission")
	}
	info, err = os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o710 {
		t.Fatalf("Listen changed the existing directory mode to %04o", mode)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const saved = "keep this file"
	if err := os.WriteFile(path, []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	if listener, err := Listen(address); err == nil {
		_ = listener.Close()
		t.Fatal("Listen replaced a regular file with a socket")
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != saved {
		t.Fatalf("file after Listen = %q, %v, want %q", content, err, saved)
	}
}

func TestRejectRelativeUnixSocket(t *testing.T) {
	const address = "unix:runtime/api.sock"
	if listener, err := Listen(address); err == nil {
		_ = listener.Close()
		t.Error("Listen accepted a relative socket path")
	} else if !strings.Contains(err.Error(), address) {
		t.Errorf("Listen error %q does not name %q", err, address)
	}
	if conn, err := Dial(address); err == nil {
		_ = conn.Close()
		t.Error("Dial accepted a relative socket path")
	} else if !strings.Contains(err.Error(), address) {
		t.Errorf("Dial error %q does not name %q", err, address)
	}
}
