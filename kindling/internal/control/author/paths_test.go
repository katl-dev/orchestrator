package author_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
)

// Wrong implementation: checking paths after the commit, or letting a
// designer's change to a .go file pass because the checks pass. The check runs
// on the uncommitted worktree, so untracked files count.
func TestChangeOutsideRolePathsFailsTheRound(t *testing.T) {
	r := gitwstest.NewRepo(t)
	r.Commit("main", map[string]string{"docs/a.md": "a\n", "main.go": "package main\n"}, "files")
	r.Fetch()
	ctx := context.Background()
	work, err := r.WS.Checkout(ctx, 1, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		t.Helper()
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Roles: map[string]config.RoleSpec{
		config.RoleDesigner:    {Paths: []string{"docs/**", "AGENTS.md", "**/*.md"}},
		config.RoleImplementer: {},
	}}

	write("docs/new/b.md")
	write("README.md")
	write("AGENTS.md")
	write("pkg/notes.md")
	if report, err := author.OutsidePaths(ctx, r.WS, cfg, work, config.RoleDesigner); err != nil || report != "" {
		t.Fatalf("documentation paths: %q, %v; want none outside", report, err)
	}

	write("main.go")
	write("pkg/new.go")
	report, err := author.OutsidePaths(ctx, r.WS, cfg, work, config.RoleDesigner)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"main.go", "pkg/new.go"} {
		if !strings.Contains(report, want) {
			t.Errorf("report does not name %s:\n%s", want, report)
		}
	}
	if strings.Contains(report, "notes.md") || strings.Contains(report, "b.md") {
		t.Errorf("report names a permitted path:\n%s", report)
	}

	if report, err := author.OutsidePaths(ctx, r.WS, cfg, work, config.RoleImplementer); err != nil || report != "" {
		t.Errorf("a role with no paths is limited: %q, %v", report, err)
	}
}
