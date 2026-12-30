package mainci

import (
	"context"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	redHead   = "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newerHead = "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// repo is a default branch and the issues filed about it.
type repo struct {
	sha   string
	jobs  []github.Job
	filed map[string]github.Issue
	made  []string // the draft key of each issue created
}

func (r *repo) Head(context.Context, string) (string, error)       { return r.sha, nil }
func (r *repo) Jobs(context.Context, string) ([]github.Job, error) { return r.jobs, nil }
func (r *repo) JobLog(context.Context, int64) (string, error)      { return "", nil }

func (r *repo) RepositoryDrafts(context.Context) (map[string]github.Issue, error) {
	return r.filed, nil
}

func (r *repo) Create(_ context.Context, _ int, _ string, d issue.Draft) (github.Issue, error) {
	i := github.Issue{Number: len(r.made) + 1, State: "open"}
	r.made = append(r.made, d.Key)
	r.filed[d.Key] = i
	return i, nil
}

func (r *repo) close() {
	for k, i := range r.filed {
		i.State = "closed"
		r.filed[k] = i
	}
}

func red(sha string) *repo {
	return &repo{sha: sha, jobs: []github.Job{{Name: "Checks", Status: "completed", Conclusion: "failure"}}, filed: map[string]github.Issue{}}
}

// restarted is a watcher that remembers nothing.
func restarted(r *repo) *Watcher { return New(r, r, func() string { return "main" }) }

func watch(t *testing.T, w *Watcher) {
	t.Helper()
	if err := w.Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestFailureIsFiledOncePerRedPeriod(t *testing.T) {
	r := red(redHead)
	watch(t, restarted(r))

	// A restart forgets what was handled; the issue remembers it.
	watch(t, restarted(r))
	r.sha = newerHead
	watch(t, restarted(r))
	if len(r.made) != 1 {
		t.Fatalf("a repeat or a newer red commit while the issue is open filed %v, want one issue", r.made)
	}

	// Once the issue is closed, the same red commit is not filed again, and a
	// newer one is.
	r.close()
	r.sha = redHead
	watch(t, restarted(r))
	if len(r.made) != 1 {
		t.Fatalf("a closed issue for the same commit led to %v, want one issue", r.made)
	}
	r.sha = "3333333ccccccccccccccccccccccccccccccccc"
	watch(t, restarted(r))
	if len(r.made) != 2 {
		t.Fatalf("a newer red commit after the issue closed led to %v, want two issues", r.made)
	}
}

func TestHeadThatIsNotRedFilesNothing(t *testing.T) {
	tests := map[string][]github.Job{
		"green":   {{Name: "Checks", Status: "completed", Conclusion: "success"}},
		"running": {{Name: "Checks", Status: "in_progress"}},
		// A cancelled run is superseded, not broken.
		"cancelled": {{Name: "Checks", Status: "completed", Conclusion: "cancelled"}},
		"none":      nil,
	}
	for name, jobs := range tests {
		t.Run(name, func(t *testing.T) {
			r := red(redHead)
			r.jobs = jobs
			watch(t, restarted(r))
			if len(r.made) != 0 {
				t.Fatalf("filed %v", r.made)
			}
		})
	}
}

// Reject treating the first read as a move, which would resync twice at
// start, and comparing with a head other than the last one read.
func TestMovedComparesWithTheLastRead(t *testing.T) {
	r := red(redHead)
	w := restarted(r)
	ctx := t.Context()
	first := w.Moved(ctx)
	if again := w.Moved(ctx); first || again {
		t.Error("an unchanged head was reported as moved")
	}
	r.sha = newerHead
	if !w.Moved(ctx) {
		t.Error("a new head was not reported as moved")
	}
	if w.Moved(ctx) {
		t.Error("the new head was reported as moved twice")
	}
}
