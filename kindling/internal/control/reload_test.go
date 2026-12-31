package control

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
)

// adapter stands in for a running harness that Reload only looks up.
type adapter struct{ agent.Harness }

// Reject a reload that keeps the role instructions read at start, applies a
// file that changes what was fixed at start, or leaves part of a refused file
// in force. Reject also one that leaves the scheduler at the old slot limit.
func TestReloadAppliesOnlyAFileItCanHonour(t *testing.T) {
	example, err := os.ReadFile("../config/kindling.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "roles"), os.DirFS("../../roles")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "kindling.toml")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	withSlots := func(n string) string {
		return strings.Replace(strings.Replace(string(example), "slots = 2", "slots = "+n, 1), "open_prs = 0", "open_prs = 3", 1)
	}
	// Only a kindling that does not update itself reads instructions from files.
	example = []byte(strings.NewReplacer(
		"update = true", "update = false",
		"[roles.planner]\n", "[roles.planner]\ninstructions = \"roles/planner.md\"\n",
	).Replace(string(example)))
	write("kindling.toml", string(example))
	cfg, err := config.Load(path, agent.Known())
	if err != nil {
		t.Fatal(err)
	}
	harnesses := map[string]agent.Harness{}
	for _, h := range cfg.UsedHarnesses() {
		harnesses[h] = adapter{}
	}
	r := gitwstest.NewRepo(t)
	logHandler := newSwapHandler(slog.NewTextHandler(io.Discard, nil))
	s := &Kindling{
		cfg:       holding(cfg),
		harnesses: harnesses,
		ws:        r.WS,
		log:       slog.New(logHandler),
		sched:     sched.New(sched.Options{Slots: cfg.Slots, Order: &backlog.Ranking{}}),
	}
	s.updates = selfupdate.New(s.config, s.log, s.ws, s.id.defaultRef)

	write("kindling.toml", withSlots("5"))
	write("roles/planner.md", "Plan it anew.\n")
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := s.config().Slots; got != 5 {
		t.Errorf("slots = %d after reload, want 5", got)
	}
	started := 0
	for started < 10 && s.sched.Start(started+1, true) {
		started++
	}
	if started != 5 {
		t.Errorf("%d jobs took a slot after reload, want 5", started)
	}
	if got := s.config().Limits.OpenPRs; got != 3 {
		t.Errorf("open_prs = %d after reload, want 3", got)
	}
	if got := s.config().Instructions[config.RolePlanner]; got != "Plan it anew.\n" {
		t.Errorf("planner instructions = %q after reload, want the file's new content", got)
	}

	// What the file sets and this build ignores must not look applied.
	write("kindling.toml", strings.Replace(withSlots("5"), "slots = 5", "slots = 5\nretired = 1", 1))
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload with a setting this build lacks: %v", err)
	}
	if got := s.snapshot().Warnings; len(got) != 1 || !strings.Contains(got[0], "retired") {
		t.Errorf("status warnings = %q, want the ignored setting", got)
	}
	write("kindling.toml", withSlots("5"))
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := s.snapshot().Warnings; len(got) != 0 {
		t.Errorf("status warnings = %q after the setting is removed", got)
	}

	for _, tc := range []struct{ name, file, want string }{
		{"repo", strings.Replace(withSlots("7"), `repo = "katl-dev/orchestrator"`, `repo = "katl-dev/katl"`, 1), "restart"},
		{"state dir", strings.Replace(withSlots("7"), `state_dir = "~/.local/share/kindling"`, `state_dir = "/elsewhere"`, 1), "restart"},
		{"trusted logins", strings.Replace(withSlots("7"), `trusted = ["<your login>"]`, `trusted = ["<your login>", "someone"]`, 1), "github.trusted"},
		{"App ID", strings.Replace(withSlots("7"), "app_id = 123456", "app_id = 654321", 1), "restart"},
		{"App key", strings.Replace(withSlots("7"), `private_key = "~/.config/kindling/app.pem"`, `private_key = "elsewhere.pem"`, 1), "restart"},
		{"issue status", strings.Replace(withSlots("7"), "[issues]", "[issue_status]\nwaiting = \"Todo\"\nin_progress = \"Doing\"\nin_review = \"Review\"\n[issues]", 1), "restart"},
		{"invalid", withSlots("0"), "positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write("kindling.toml", tc.file)
			err := s.Reload()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Reload = %v, want an error mentioning %q", err, tc.want)
			}
			if got := s.config().Slots; got != 5 {
				t.Errorf("slots = %d after a refused reload, want the 5 in force", got)
			}
		})
	}

	// An empty source list must neither compare all paths nor discard the
	// build revision needed when the rule is enabled again.
	t.Run("rebuild sources", func(t *testing.T) {
		s.id.defaultBranch = "main"
		s.setBuildCommit(r.Run(r.Origin, "rev-parse", "main"))
		r.Commit("main", map[string]string{"kindling/x.go": "package main\n"}, "change kindling")
		var logs bytes.Buffer
		logHandler.capture(&logs, slog.LevelInfo)
		enabled := withSlots("5")
		disabled := strings.Replace(enabled, "sources = [", "# sources = [", 1)
		for _, tc := range []struct {
			file   string
			behind bool
		}{{disabled, false}, {enabled, true}, {disabled, false}, {enabled, true}} {
			write("kindling.toml", tc.file)
			if err := s.Reload(); err != nil {
				t.Fatal(err)
			}
			if err := s.checkBuild(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := s.snapshot().Behind; (got != "") != tc.behind {
				t.Fatalf("behind = %q, want warning = %v", got, tc.behind)
			}
			s.updates.Now = func() time.Time { return time.Now().Add(30 * time.Minute) }
			if got := s.updates.Due(false); got != tc.behind {
				t.Errorf("update clock started = %v, want %v", got, tc.behind)
			}
			s.updates.Now = time.Now
		}
		if got := strings.Count(logs.String(), "holds changes under self.sources"); got != 1 {
			t.Errorf("warned %d times for one head, want 1", got)
		}
	})

	t.Run("harness not running", func(t *testing.T) {
		write("kindling.toml", withSlots("7"))
		used := s.config().UsedHarnesses()
		delete(s.harnesses, used[0])
		if err := s.Reload(); err == nil || !strings.Contains(err.Error(), used[0]) {
			t.Fatalf("Reload = %v, want an error naming harness %s", err, used[0])
		}
		if got := s.config().Slots; got != 5 {
			t.Errorf("slots = %d after a refused reload, want the 5 in force", got)
		}
	})
}
