package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Known returns the capabilities of every harness kindling has an adapter for,
// keyed by the name profiles use.
func Known() map[string]Capabilities {
	return map[string]Capabilities{
		"claude": (&Claude{}).Capabilities(),
		"codex":  (&Codex{}).Capabilities(),
	}
}

// New builds the adapter for a harness. bin is looked up on PATH and must
// resolve into /nix/store, the only host path an attempt can see. auth is the
// harness's sign-in on the host. stateDir is a directory kindling owns for this
// harness.
func New(name, bin, auth, stateDir string) (Harness, error) {
	bin, err := storeBinary(bin)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(auth); err != nil {
		return nil, fmt.Errorf("%s sign-in: %w", name, err)
	}
	switch name {
	case "claude":
		// auth is the credentials file, mounted over this placeholder.
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(filepath.Join(stateDir, ".credentials.json"), os.O_CREATE|os.O_RDONLY, 0o600)
		if err != nil {
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		return &Claude{Bin: bin, ConfigDir: stateDir, Credentials: auth}, nil
	case "codex":
		// auth is CODEX_HOME, which holds the sign-in and the sessions.
		if _, err := os.Stat(filepath.Join(auth, "auth.json")); err != nil {
			return nil, fmt.Errorf("codex sign-in: %w", err)
		}
		return &Codex{Bin: bin, Home: auth}, nil
	}
	return nil, fmt.Errorf("no adapter for harness %q", name)
}

func storeBinary(name string) (string, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	if p, err = filepath.EvalSymlinks(p); err != nil {
		return "", err
	}
	if !strings.HasPrefix(p, "/nix/store/") {
		return "", fmt.Errorf("%s resolves to %s, outside /nix/store, which attempts cannot see", name, p)
	}
	return p, nil
}
