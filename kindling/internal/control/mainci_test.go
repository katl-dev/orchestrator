package control

import (
	"context"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const redHead = "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func (f *fixture) watch() {
	f.t.Helper()
	if err := f.s.main.Watch(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func TestDefaultBranchFailureFilesOneBug(t *testing.T) {
	f := newFiling(t)
	f.edit(func(st *githubtest.State) { st.MainLog = "setup\nerror: GOFLAGS overlaps\n```\nclosing fence\n" })
	f.fake().SetMain(redHead,
		github.Job{Name: "Checks", Status: "completed", Conclusion: "success"},
		githubtest.FailedJob("Publish control plane image"),
		githubtest.FailedJob("CI"),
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
