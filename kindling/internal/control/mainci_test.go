package control

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const (
	redHead   = "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newerHead = "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// head sets the default branch's head and the jobs its runs have.
func (f *fixture) head(sha string, jobs ...github.Job) {
	f.t.Helper()
	f.edit(func(st *githubtest.State) { st.MainSHA, st.MainJobs = sha, jobs })
}

func failedJob(name string) github.Job {
	return github.Job{ID: 9, Name: name, Status: "completed", Conclusion: "failure", URL: "https://example.test/job/" + name}
}

func (f *fixture) watch() {
	f.t.Helper()
	if err := f.s.watchDefaultBranch(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func TestDefaultBranchFailureFilesOneBug(t *testing.T) {
	f := newFiling(t)
	f.edit(func(st *githubtest.State) { st.MainLog = "setup\nerror: GOFLAGS overlaps\n```\nclosing fence\n" })
	f.head(redHead,
		github.Job{Name: "Checks", Status: "completed", Conclusion: "success"},
		failedJob("Publish control plane image"),
		failedJob("CI"),
	)

	f.watch()

	got := f.created()
	if len(got) != 1 {
		t.Fatalf("filed %d issues, want 1 for every failed job of the commit", len(got))
	}
	ghIssue := got[0]
	githubtest.AssertPriority(t, ghIssue, "p0")
	for _, l := range []string{issue.LabelTask, issue.LabelBug} {
		if !ghIssue.HasLabel(l) {
			t.Errorf("labels = %v, want %s", ghIssue.Labels, l)
		}
	}
	for _, want := range []string{"1111111", "Publish control plane image", "[CI](https://example.test/job/CI)", "error: GOFLAGS overlaps", "Done when"} {
		if !strings.Contains(ghIssue.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, ghIssue.Body)
		}
	}
	if strings.Count(ghIssue.Body, "```") != 2 {
		t.Errorf("a fence in the log must not close the one around it:\n%s", ghIssue.Body)
	}
}

func TestDefaultBranchFailureIsFiledOncePerRedPeriod(t *testing.T) {
	f := newFiling(t)
	f.head(redHead, failedJob("Checks"))
	f.watch()
	first := f.created()
	if len(first) != 1 {
		t.Fatalf("filed %d issues, want 1", len(first))
	}

	// A restart forgets what was handled; the issue on GitHub remembers it.
	f.s.mainHandled = ""
	f.watch()
	f.head(newerHead, failedJob("Checks"))
	f.watch()
	if got := f.created(); len(got) != 1 {
		t.Fatalf("a repeat or a newer red commit while the issue is open filed %d issues, want 1", len(got))
	}

	// Once the issue is closed, the same red commit is not filed again, and a
	// newer one is.
	f.edit(func(st *githubtest.State) {
		st.Update(first[0].Number, func(i *github.Issue) { i.State = "closed" })
	})
	f.head(redHead, failedJob("Checks"))
	f.s.mainHandled = ""
	f.watch()
	if got := f.created(); len(got) != 1 {
		t.Fatalf("a closed issue for the same commit led to %d issues, want 1", len(got))
	}
	f.head("3333333ccccccccccccccccccccccccccccccccc", failedJob("Checks"))
	f.watch()
	if got := f.created(); len(got) != 2 {
		t.Fatalf("a newer red commit after the issue closed led to %d issues, want 2", len(got))
	}
}

func TestDefaultBranchThatIsNotRedFilesNothing(t *testing.T) {
	tests := map[string][]github.Job{
		"green":   {{Name: "Checks", Status: "completed", Conclusion: "success"}},
		"running": {{Name: "Checks", Status: "in_progress"}},
		// A cancelled run is superseded, not broken.
		"cancelled": {{Name: "Checks", Status: "completed", Conclusion: "cancelled"}},
		"none":      nil,
	}
	for name, jobs := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			f.s.config().Issues = config.Issues{Labels: []string{"kindling"}}
			f.head(redHead, jobs...)
			f.watch()
			if got := f.created(); len(got) != 0 {
				t.Fatalf("filed %v", got)
			}
		})
	}
}

func TestLogTailKeepsTheEndWithinTheLimits(t *testing.T) {
	var lines []string
	for i := range 500 {
		lines = append(lines, fmt.Sprintf("line %d %s", i, strings.Repeat("x", 100)))
	}
	got := logTail(strings.Join(lines, "\n"))
	if len(got) > logBytes || !strings.HasSuffix(got, "line 499 "+strings.Repeat("x", 100)) {
		t.Fatalf("tail is %d bytes and ends %q", len(got), got[max(0, len(got)-20):])
	}
	if strings.HasPrefix(got, "line 4") && !strings.HasPrefix(got, "line 4") || strings.Contains(got, "\x00") {
		t.Fatal("bad tail")
	}
}
