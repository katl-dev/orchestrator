package control

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func TestSelects(t *testing.T) {
	s := &Kindling{cfg: &config.Config{Issues: config.Issues{Exclude: []string{"kindling/skip"}}}, authors: []string{"me"}}
	issue := func(author string, labels ...string) github.Issue {
		i := github.Issue{User: github.User{Login: author}}
		for _, l := range labels {
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
		return i
	}
	tests := []struct {
		name  string
		issue github.Issue
		want  bool
	}{
		{"allowed author", issue("me", "kind/task"), true},
		{"other author", issue("someone", "kind/task"), false},
		{"excluded label", issue("me", "kind/task", "kindling/skip"), false},
	}
	for _, tt := range tests {
		if got := s.selects(tt.issue); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestIdleUntilUnblocked(t *testing.T) {
	blocked := github.Issue{Dependencies: github.Dependencies{BlockedBy: 2}}
	if !idleUntilUnblocked(blocked, false) {
		t.Error("a blocked issue with no PR is reconciled")
	}
	// A blocker that reopens must not stall a PR already in review.
	if idleUntilUnblocked(blocked, true) {
		t.Error("a blocked issue with a PR is skipped")
	}
	if idleUntilUnblocked(github.Issue{}, false) {
		t.Error("an unblocked issue is skipped")
	}
}

func TestBranchIssue(t *testing.T) {
	for branch, want := range map[string]int{"kindling/issue-6": 6, "kindling/issue-6x": 0, "push-abc": 0, "kindling/issue-": 0} {
		n, ok := branchIssue(branch)
		if n != want || ok != (want != 0) {
			t.Errorf("%s: got %d, %v", branch, n, ok)
		}
	}
}

func TestLogsOnlyChanges(t *testing.T) {
	var out bytes.Buffer
	s := &Kindling{log: slog.New(slog.NewTextHandler(&out, nil)), status: map[int]IssueState{}, running: map[int]*job{}}
	ci := action{kind: actWait, reason: "CI running on abc"}
	o := observed{issue: openIssue()}

	if !s.setStatus(o, ci, nil) || s.setStatus(o, ci, nil) {
		t.Error("setStatus must report the first decision as a change and a repeat as none")
	}
	if !s.setStatus(o, action{kind: actReview, reason: "head abc not reviewed"}, nil) {
		t.Error("a new step is not reported as a change")
	}

	s.setStatus(o, ci, nil)
	s.logIfIdle()
	s.logIfIdle()
	if got := strings.Count(out.String(), "idle"); got != 1 {
		t.Fatalf("idle logged %d times for one unchanged state:\n%s", got, &out)
	}
	if !strings.Contains(out.String(), "#7 wait: CI running on abc") {
		t.Errorf("idle log does not say what the issue waits on:\n%s", &out)
	}

	// Work in between means the next idle state is news, even if it matches.
	s.running[7] = &job{}
	s.logIfIdle()
	delete(s.running, 7)
	s.logIfIdle()
	if got := strings.Count(out.String(), "idle"); got != 2 {
		t.Errorf("idle logged %d times; want once more after a job ran:\n%s", got, &out)
	}
}

// An issue that left the selection, such as one closed by its merge, is never
// reconciled again, so the idle log must not keep reporting its last step.
func TestFinishesUnselectedIssues(t *testing.T) {
	var out bytes.Buffer
	s := &Kindling{cfg: &config.Config{}, log: slog.New(slog.NewTextHandler(&out, nil)), status: map[int]IssueState{}, running: map[int]*job{}}
	merge := action{kind: actMerge, reason: "approved, green and up to date"}
	for _, n := range []int{7, 8, 9} {
		s.setStatus(observed{issue: github.Issue{Number: n, State: "open"}}, merge, nil)
	}
	s.running[8] = &job{}

	s.finishUnselected(map[int]bool{9: true})
	delete(s.running, 8)
	s.logIfIdle()

	if strings.Contains(out.String(), "#7") {
		t.Errorf("idle log still reports the closed issue:\n%s", &out)
	}
	if !strings.Contains(out.String(), "#8") || !strings.Contains(out.String(), "#9") {
		t.Errorf("idle log lost an issue with a job in flight or a selected one:\n%s", &out)
	}
	if st := s.snapshot(); len(st.Issues) != 3 {
		t.Errorf("status lists %d issues; a finished issue must stay for its spend", len(st.Issues))
	}
}

// When every issue waits on a blocker, the log must say so rather than read
// like any other idle state.
func TestIdleSaysWhenEveryIssueIsBlocked(t *testing.T) {
	var out bytes.Buffer
	s := &Kindling{cfg: &config.Config{}, log: slog.New(slog.NewTextHandler(&out, nil)), status: map[int]IssueState{}, running: map[int]*job{}}
	s.logIfIdle()
	if !strings.Contains(out.String(), "no open issue is selected") {
		t.Errorf("with no issues:\n%s", &out)
	}

	for _, n := range []int{3, 4} {
		s.setBlocked(github.Issue{Number: n, Dependencies: github.Dependencies{BlockedBy: 1}},
			[]github.Issue{{Number: 13, Title: "Later"}}, map[int]string{13: "carries `kindling/skip`"})
	}
	if got := s.status[3].Reason; got != "blocked by #13 (Later; not worked: carries `kindling/skip`)" {
		t.Errorf("reason = %q", got)
	}
	s.logIfIdle()
	if !strings.Contains(out.String(), "every selected issue is blocked") || !strings.Contains(out.String(), "blocked=2") {
		t.Errorf("with only blocked issues:\n%s", &out)
	}

	s.setStatus(observed{issue: openIssue()}, action{kind: actWait, reason: "CI running on abc"}, nil)
	s.logIfIdle()
	if !strings.Contains(out.String(), "nothing to progress until GitHub changes") {
		t.Errorf("with an unblocked issue waiting:\n%s", &out)
	}
}
