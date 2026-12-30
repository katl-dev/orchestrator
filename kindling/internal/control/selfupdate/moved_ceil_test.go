package selfupdate

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
)

// Rejects using elapsed time since a lone failure or failed builds from before
// the fix as evidence that the corrected build keeps failing, and restarting
// the failure clock on a new head.
func TestCeilingFailureSinceSpansTheBound(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after []time.Duration // ages of failed builds without and with the fix
		advanceHead   bool
		reported      bool
	}{
		{name: "one failure", after: []time.Duration{5 * time.Hour}},
		{name: "failures short of the bound", after: []time.Duration{3*time.Hour + 59*time.Minute, 0}},
		{name: "failures containing the fix", before: []time.Duration{6 * time.Hour}, after: []time.Duration{4 * time.Hour, 0}, reported: true},
		{name: "failures before the fix", before: []time.Duration{6 * time.Hour, 5 * time.Hour}, after: []time.Duration{0}},
		{name: "successive heads", after: []time.Duration{4 * time.Hour, 2 * time.Hour, 0}, advanceHead: true, reported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := gitwstest.NewRepo(t)
			cfg := &config.Config{}
			u := New(func() *config.Config { return cfg }, slog.New(slog.DiscardHandler), repo.WS, func() string { return "origin/main" })
			now, builds := time.Now(), 0
			fail := func(commit string, age time.Duration) {
				builds++
				u.Now = func() time.Time { return now.Add(-age) }
				u.Finish(commit, fmt.Errorf("start-up check %d", builds))
			}
			old := repo.Commit("main", map[string]string{"before.go": "package main\n"}, "before the fix")
			for _, age := range tc.before {
				fail(old, age)
			}
			merged := repo.Commit("main", map[string]string{"fix.go": "package main\n"}, "the fix")
			head := repo.Commit("main", map[string]string{"later.go": "package main\n"}, "after the fix")
			for i, age := range tc.after {
				if tc.advanceHead && i > 0 {
					head = repo.Commit("main", map[string]string{fmt.Sprintf("later%d.go", i): "package main\n"}, "advance")
				}
				fail(head, age)
			}
			if err := repo.WS.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}

			message, err := u.FailureSince(t.Context(), merged)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.reported {
				if message != "" {
					t.Fatalf("message = %q, want none", message)
				}
				return
			}
			if want := fmt.Sprintf("start-up check %d", builds); !strings.Contains(message, want) || !strings.Contains(message, head[:7]) {
				t.Fatalf("message = %q, want the latest failure of %s", message, head)
			}
		})
	}
}
