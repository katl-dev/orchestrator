package window

import (
	"context"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

// scripted is the context the loop lends a window review, answering its turns
// with results in order.
type scripted struct {
	jobstest.Context
	results []string
	broken  string // the revision whose shell does not load
}

func (s *scripted) Checkout(ctx context.Context, rev string, staged bool) (jobs.Work, error) {
	if rev == s.broken {
		return brokenShell{&jobstest.Tree{}}, nil
	}
	return s.Context.Checkout(ctx, rev, staged)
}

type brokenShell struct{ *jobstest.Tree }

func (brokenShell) Shell(context.Context, bool) (string, error) { return "shell does not load", nil }

// judged is a fixture whose reviews h answers, with a filing that stands an
// open issue for each draft.
func judged(t *testing.T, h *scripted) *fixture {
	t.Helper()
	f := newFixture(t)
	f.configure(func(c *config.Config) { c.Limits.AttemptTimeout.Duration = time.Minute })
	h.Answer = func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		n := len(h.Turns) - 1
		if n >= len(h.results) {
			t.Fatalf("turn %d is not scripted", n+1)
		}
		return jobs.Reply{Result: []byte(h.results[n]), Session: "s1"}, nil
	}
	f.agent = h
	f.filing.number, f.filing.open = 80, github.Issue{Number: 80, State: "open"}
	f.add(f.filing.open)
	return f
}

func hotAnswers(t *testing.T, decisions map[string]string) string {
	t.Helper()
	var answers []roles.SpreadAnswer
	for path, decision := range decisions {
		answers = append(answers, windowAnswer(hotKey(path), decision))
	}
	return mustJSON(t, windowResult{Status: "done", SpreadAnswers: answers})
}
