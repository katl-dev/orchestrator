package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
)

var caps = map[string]agent.Capabilities{
	"claude": {Efforts: []string{"low", "medium", "high"}},
	"codex":  {Efforts: []string{"low", "medium", "high"}},
}

func TestExampleLoads(t *testing.T) {
	c, err := Load("../../kindling.example.toml", caps)
	if err != nil {
		t.Fatal(err)
	}
	if c.Instructions[RoleImplementer] == "" || c.Instructions[RoleReviewer] == "" || c.Instructions[RoleArchitect] == "" {
		t.Error("role instructions not read")
	}
	if p, ok := c.Price("claude-sonnet-5-5"); !ok || p.Output != 10 {
		t.Errorf("sonnet price = %+v, %v", p, ok)
	}
	if len(c.Commands.Fix) != 1 || len(c.Commands.Fix[0]) != 3 || len(c.Issues.Exclude) != 1 {
		t.Errorf("fix = %q, exclude = %q", c.Commands.Fix, c.Issues.Exclude)
	}
}

func TestRejectsSettingsAHarnessWouldIgnore(t *testing.T) {
	example, err := os.ReadFile("../../kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, old, new, want string
	}{
		{"unknown effort", `"codex/sol/medium", "claude/opus/high"]`, `"claude/sonnet/turbo"]`, `does not support effort "turbo"`},
		{"unknown model alias", `"codex/sol/medium", "claude/opus/high"]`, `"claude/sonata/low"]`, `no model "claude/sonata"`},
		{"unknown harness", `"codex/sol/medium", "claude/opus/high"]`, `"gemini/pro/low"]`, `unknown harness "gemini"`},
		{"one reviewer family", `["codex/sol/medium", "claude/opus/medium"]`, `["claude/opus/medium", "claude/sonnet/low"]`, "two model families"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(string(example), tt.old) {
				t.Fatalf("example no longer contains %q", tt.old)
			}
			dir := t.TempDir()
			if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "kindling.toml")
			if err := os.WriteFile(path, []byte(strings.Replace(string(example), tt.old, tt.new, 1)), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path, caps); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one mentioning %q", err, tt.want)
			}
		})
	}
}

// Kindling's own path cannot be configured away.
func TestSelfPathsAlwaysHoldKindling(t *testing.T) {
	example, err := os.ReadFile("../../kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	load := func(paths string) (*Config, error) {
		dir := t.TempDir()
		if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "kindling.toml")
		if err := os.WriteFile(path, []byte(strings.Replace(string(example), `paths = ["kindling/"]`, paths, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		return Load(path, caps)
	}
	for _, paths := range []string{"", "paths = []", `paths = ["issues/"]`} {
		c, err := load(paths)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(c.Self.Paths, "kindling/") {
			t.Errorf("%q: paths = %q", paths, c.Self.Paths)
		}
	}
	for _, paths := range []string{`paths = [":(exclude)kindling"]`, `paths = [""]`} {
		if _, err := load(paths); err == nil {
			t.Errorf("%q accepted", paths)
		}
	}
}
