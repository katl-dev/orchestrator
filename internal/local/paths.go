// Package local assembles the control plane and runner on one machine.
package local

import (
	"errors"
	"os"
	"path/filepath"
)

func dataDir(lookup func(string) (string, bool)) (string, error) {
	if dir, _ := lookup("XDG_DATA_HOME"); dir != "" {
		return filepath.Join(dir, "seter"), nil
	}
	if home, _ := lookup("HOME"); home != "" {
		return filepath.Join(home, ".local", "share", "seter"), nil
	}
	return "", errors.New("XDG_DATA_HOME or HOME must be set")
}

func socketAddress(lookup func(string) (string, bool)) (string, error) {
	dir, _ := lookup("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(dir) {
		return "", errors.New("XDG_RUNTIME_DIR must be an absolute path")
	}
	return "unix:" + filepath.Join(dir, "seter", "api.sock"), nil
}

// Credentials reads the local API address and the existing maintainer token.
func Credentials(lookup func(string) (string, bool)) (address, token string, err error) {
	address, err = socketAddress(lookup)
	if err != nil {
		return "", "", err
	}
	dir, err := dataDir(lookup)
	if err != nil {
		return "", "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, "token"))
	if err != nil {
		return "", "", err
	}
	return address, string(data), nil
}
