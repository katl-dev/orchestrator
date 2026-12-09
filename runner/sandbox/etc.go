package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WriteEtc prepares the fixed identity and resolver files in dir. A repeat
// compares the content and replaces only differing files, by atomic rename.
func WriteEtc(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, file := range []struct{ name, content string }{
		{"passwd", fmt.Sprintf("%s:x:%d:%d::%s:/bin/sh\n", User, UID, GID, HomeDir)},
		{"group", fmt.Sprintf("%s:x:%d:\n", User, GID)},
		{"hostname", Hostname + "\n"},
		{"resolv.conf", "nameserver " + DNSForward + "\n"},
	} {
		if err := writeIfChanged(dir, file.name, file.content); err != nil {
			return fmt.Errorf("write sandbox %s: %w", file.name, err)
		}
	}
	return nil
}

func writeIfChanged(dir, name, content string) error {
	path := filepath.Join(dir, name)
	old, err := os.ReadFile(path)
	if err == nil && string(old) == content {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.WriteString(content)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
