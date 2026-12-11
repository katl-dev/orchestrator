package standalone_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/standalone"
)

// pathWith puts executables named after the adapters on PATH.
func pathWith(t *testing.T, names ...string) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
}

func TestSandboxHarnessesDeclareSignInsUnderTheSandboxHome(t *testing.T) {
	pathWith(t, "codex", "claude")
	env := map[string]string{"HOME": "/host/home", "CODEX_HOME": "/elsewhere", "CLAUDE_CONFIG_DIR": "/elsewhere"}
	harnesses, err := standalone.SandboxHarnesses(func(name string) string { return env[name] })
	if err != nil {
		t.Fatal(err)
	}
	if len(harnesses) != 2 {
		t.Fatalf("harnesses = %v, want codex and claude", harnesses)
	}
	launch, err := harnesses["codex"].Prepare(agent.Spec{
		Profile: agent.Profile{Harness: "codex", Model: "m", Effort: "high"}, ModelID: "id",
		LaunchDir: t.TempDir(), Access: agent.ReadOnly, ResultSchema: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/home/agent/.codex/auth.json"}; !slices.Equal(launch.Needs.CredentialPaths, want) {
		t.Errorf("codex credential paths = %q, want %q", launch.Needs.CredentialPaths, want)
	}
	if want := []string{"CODEX_HOME=/home/agent/.codex"}; !slices.Equal(launch.Env, want) {
		t.Errorf("codex env = %q, want %q", launch.Env, want)
	}
}
