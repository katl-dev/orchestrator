package control

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func TestSettleReconcileEpicSplitWait(t *testing.T) {
	var logs bytes.Buffer
	const n = 7
	s := &Kindling{
		log:      slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		sched:    sched.New(sched.Options{Order: &backlog.Ranking{}}),
		failures: map[int]int{n: 1},
	}
	for range 3 {
		s.settleReconcile(n, fmt.Errorf("placement: %w", filing.ErrSplitPending))
		if count, ok := s.failures[n]; ok {
			t.Fatalf("waiting left a failure count of %d", count)
		}
	}
	if got := logs.String(); strings.Contains(got, "level=ERROR") || !strings.Contains(got, `level=DEBUG msg="waiting for epic split"`) {
		t.Fatalf("unexpected log for a wait: %s", got)
	}

	s.settleReconcile(n, errors.New("a failed reconcile"))
	if s.failures[n] != 1 || !strings.Contains(logs.String(), "level=ERROR msg=reconcile") {
		t.Fatalf("failure should log and start a new retry streak: count %d, logs %s", s.failures[n], &logs)
	}
}

// Listing a login twice, including kindling's own, must admit it only once.
func TestAdmittedAuthors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		trusted, want []string
	}{
		{"distinct", []string{"a", "b"}, []string{"kindling-bot", "a", "b"}},
		{"duplicates", []string{"a", "b", "a", "kindling-bot"}, []string{"kindling-bot", "a", "b"}},
		{"shared login", []string{"kindling-bot"}, []string{"kindling-bot"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := admittedAuthors("kindling-bot", tc.trusted)
			if !slices.Equal(got, tc.want) {
				t.Errorf("admitted authors = %q, want %q", got, tc.want)
			}
		})
	}
}

// Admitting only one trusted login drops the second login's issue before briefing.
func TestAdmittedIssuesReachBriefs(t *testing.T) {
	f := newFixture(t, issue.LabelTask)
	f.s.self = "kindling-bot"
	f.s.authors = admittedAuthors(f.s.self, f.s.trusted)
	f.s.config().Issues.Labels = []string{issue.LabelTask}
	f.edit(func(st *githubtest.State) { st.ListGraph = true })
	logins := []string{"kindling-bot", "a", "b", "other"}
	for index, login := range logins {
		n := 8 + index
		i := stallIssue(n, issue.LabelTask)
		i.User.Login = login
		i.Body = "Body written by " + login
		f.add(i)
		f.edit(func(st *githubtest.State) { st.AddComment(n, "other", "Outsider comment") })
	}

	ctx := context.Background()
	f.s.resync(ctx)
	var briefs strings.Builder
	for index, login := range logins {
		n := 8 + index
		if f.s.selected[n] != (login != "other") {
			t.Errorf("selected issue #%d = %t", n, f.s.selected[n])
		}
		if !f.s.selected[n] {
			continue
		}
		o, err := f.s.reader.Read(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		brief, err := f.s.briefs.ImplementBrief(ctx, o.Snapshot, nil)
		if err != nil {
			t.Fatal(err)
		}
		briefs.WriteString(brief)
	}
	for _, login := range logins {
		if shown := strings.Contains(briefs.String(), "Body written by "+login); shown != (login != "other") {
			t.Errorf("brief shows issue body by %q = %t", login, shown)
		}
	}
	if strings.Contains(briefs.String(), "Outsider comment") {
		t.Error("brief shows an unadmitted comment")
	}
}

func TestSelects(t *testing.T) {
	s := &Kindling{cfg: holding(&config.Config{Issues: config.Issues{Exclude: []string{"kindling/skip"}}}), authors: []string{"me"}}
	ghIssue := func(author string, labels ...string) github.Issue {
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
		{"allowed author", ghIssue("me", "kind/task"), true},
		{"other author", ghIssue("someone", "kind/task"), false},
		{"excluded label", ghIssue("me", "kind/task", "kindling/skip"), false},
	}
	for _, tt := range tests {
		if got := s.Selects(tt.issue); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestIdleUntilUnblocked(t *testing.T) {
	blocked := github.Issue{Dependencies: github.Dependencies{BlockedBy: 2}}
	if !idleUntilUnblocked(blocked, false, false) {
		t.Error("a blocked issue with no PR is reconciled")
	}
	// A blocker that reopens must not stall a PR already in review.
	if idleUntilUnblocked(blocked, true, false) {
		t.Error("a blocked issue with a PR is skipped")
	}
	if idleUntilUnblocked(github.Issue{}, false, false) {
		t.Error("an unblocked issue is skipped")
	}
	// An ancestor's blocker holds an issue that has none of its own.
	if !idleUntilUnblocked(github.Issue{}, false, true) {
		t.Error("an issue held only by an ancestor's blocker is reconciled")
	}
	// A parent is derived on every pass, so that its count and its closing
	// never wait on its own blockers.
	parent := github.Issue{Type: typed(issue.TypeEpic), Dependencies: github.Dependencies{BlockedBy: 1}, SubIssues: github.SubIssuesSummary{Total: 2}}
	if idleUntilUnblocked(parent, false, false) || idleUntilUnblocked(parent, false, true) {
		t.Error("a parent with a blocker is skipped")
	}
	// Any other issue with sub-issues idles on its blockers like one without.
	followUp := parent
	followUp.Type = typed("Task")
	if !idleUntilUnblocked(followUp, false, false) {
		t.Error("an issue that is not an epic is reconciled for its sub-issues")
	}
}

func TestBranchIssue(t *testing.T) {
	for branch, want := range map[string]int{"kindling/issue-6": 6, "kindling/issue-6x": 0, "push-abc": 0, "kindling/issue-": 0} {
		n, ok := issue.BranchIssue(branch)
		if n != want || ok != (want != 0) {
			t.Errorf("%s: got %d, %v", branch, n, ok)
		}
	}
}

func TestLogsOnlyChanges(t *testing.T) {
	var out bytes.Buffer
	s := &Kindling{log: slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})), status: map[int]status.IssueState{}, running: map[int]*attempt.Job{}}
	ci := decide.Action{Kind: decide.ActWait, Reason: "CI running on abc"}
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}}

	if !s.setStatus(o, ci) || s.setStatus(o, ci) {
		t.Error("setStatus must report the first decision as a change and a repeat as none")
	}
	if !s.setStatus(o, decide.Action{Kind: decide.ActReview, Reason: "head abc not reviewed"}) {
		t.Error("a new step is not reported as a change")
	}

	s.setStatus(o, ci)
	s.logIfIdle()
	s.logIfIdle()
	if got := strings.Count(out.String(), "idle"); got != 1 {
		t.Fatalf("idle logged %d times for one unchanged state:\n%s", got, &out)
	}
	if !strings.Contains(out.String(), "#7 wait: CI running on abc") {
		t.Errorf("idle log does not say what the issue waits on:\n%s", &out)
	}

	// Work in between means the next idle state is news, even if it matches.
	s.running[7] = &attempt.Job{}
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
	s := &Kindling{updates: &selfupdate.Updater{}, sched: sched.New(sched.Options{Order: &backlog.Ranking{}}), cfg: holding(&config.Config{}), log: slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})), status: map[int]status.IssueState{}, running: map[int]*attempt.Job{}}
	merge := decide.Action{Kind: decide.ActMerge, Reason: "approved, green and up to date"}
	for _, n := range []int{7, 8, 9} {
		s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n, State: "open"}}}}, merge)
	}
	s.running[8] = &attempt.Job{}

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
	s := &Kindling{log: slog.New(slog.NewTextHandler(&out, nil)), status: map[int]status.IssueState{}, running: map[int]*attempt.Job{}}
	s.logIfIdle()
	if !strings.Contains(out.String(), "no open issue is selected") {
		t.Errorf("with no issues:\n%s", &out)
	}

	for _, n := range []int{3, 4} {
		s.setBlocked(github.Issue{Number: n, Dependencies: github.Dependencies{BlockedBy: 1}}, nil, nil, nil)
	}
	s.logIfIdle()
	if !strings.Contains(out.String(), "every selected issue is blocked") || !strings.Contains(out.String(), "blocked=2") {
		t.Errorf("with only blocked issues:\n%s", &out)
	}

	s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}}, decide.Action{Kind: decide.ActWait, Reason: "CI running on abc"})
	s.logIfIdle()
	if !strings.Contains(out.String(), "nothing to progress until GitHub changes") {
		t.Errorf("with an unblocked issue waiting:\n%s", &out)
	}
}

// A selected issue blocked by a parent waits on the parent's open sub-issues
// that kindling will never work, and the reason names them so that the
// maintainer sees what the wait depends on. A sub-issue that is selected is
// not named, since kindling will work it.
func TestBlockedReasonNamesSubIssuesKindlingWillNotWork(t *testing.T) {
	s := &Kindling{cfg: holding(&config.Config{Issues: config.Issues{Labels: []string{"kind/task"}}}), authors: []string{"me"}}
	sub := func(n int, labels ...string) github.Issue {
		i := github.Issue{Number: n, Title: fmt.Sprintf("part %d", n), State: "open", User: github.User{Login: "me"}}
		for _, l := range labels {
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
		return i
	}
	parent := github.Issue{Number: 9, Title: "parent", State: "open", Type: typed(issue.TypeEpic), SubIssues: github.SubIssuesSummary{Total: 3}}
	nested := sub(12, "kind/task")
	nested.Type, nested.SubIssues.Total = typed(issue.TypeEpic), 1

	unworked := s.unworkedSubIssues(context.Background(), []github.Issue{parent}, map[int][]github.Issue{
		9: {sub(10), sub(11, "kind/task"), nested},
	}, map[int]bool{11: true})
	reason := backlog.BlockedReason(github.Issue{Number: 7}, []github.Issue{parent}, unworked, nil)

	if !strings.Contains(reason, "#9") || !strings.Contains(reason, "#10 (part 10)") {
		t.Errorf("reason = %q, want the parent #9 and the unlabelled sub-issue #10", reason)
	}
	if strings.Contains(reason, "#11") || strings.Contains(reason, "#12") {
		t.Errorf("reason = %q names a sub-issue kindling works or that is a parent", reason)
	}
}

// Started work stays visible between jobs: a pull request or a recorded attempt
// marks it, an untouched issue is not, and finishing an issue clears the mark.
func TestStatusMarksStartedWork(t *testing.T) {
	s := &Kindling{updates: &selfupdate.Updater{}, sched: sched.New(sched.Options{Order: &backlog.Ranking{}}), cfg: holding(&config.Config{}), log: slog.New(slog.NewTextHandler(io.Discard, nil)), status: map[int]status.IssueState{}, running: map[int]*attempt.Job{}}
	wait := decide.Action{Kind: decide.ActWait, Reason: "CI running on abc"}
	fresh := decidetest.OpenIssue()
	withPR := github.Issue{Number: 8, State: "open"}
	withAttempt := github.Issue{Number: 9, State: "open"}

	s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: fresh}}}, wait)
	s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: withPR, PR: &github.PR{Number: 31}}}}, wait)
	s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: withAttempt, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.AttemptRow("implementer")}}}}}, wait)

	got := map[int]status.IssueState{}
	for _, is := range s.snapshot().Issues {
		got[is.Number] = is
	}
	if got[7].Started || !got[8].Started || got[8].PR != 31 || !got[9].Started || got[9].PR != 0 {
		t.Errorf("started marks wrong: %+v", got)
	}

	s.finishUnselected(map[int]bool{})
	for _, is := range s.snapshot().Issues {
		if is.Started || is.PR != 0 {
			t.Errorf("#%d is still in progress after leaving the selection: %+v", is.Number, is)
		}
	}
}

// Reject exposing every observed blocker during a CI wait, and keeping
// blocker numbers after an issue has left the selection.
func TestStatusReportsCurrentBlockers(t *testing.T) {
	s := &Kindling{updates: &selfupdate.Updater{}, sched: sched.New(sched.Options{Order: &backlog.Ranking{}}), cfg: holding(&config.Config{}), log: slog.New(slog.NewTextHandler(io.Discard, nil)), status: map[int]status.IssueState{}}
	blocker := github.Issue{Number: 42, Title: "Blocker"}
	blocked := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}, BlockedBy: []int{blocker.Number}}}
	s.setStatus(blocked, derive(blocked, config.Limits{}))
	blocked.BlockedBy[0] = 50 // The status owns the numbers from the recorded decision.
	s.setBlocked(github.Issue{Number: 8}, []github.Issue{blocker}, nil, nil)

	ci := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 9, State: "open"}, PR: githubtest.OpenPR("abc", false), CI: issue.CIPending}, BlockedBy: []int{blocker.Number}}}
	s.setStatus(ci, derive(ci, config.Limits{}))

	st := s.snapshot()
	if len(st.Issues) != 3 {
		t.Fatalf("status has %d issues, want 3", len(st.Issues))
	}
	for _, is := range st.Issues {
		if is.Number == ci.Issue.Number {
			if is.Reason != "CI running on abc" || len(is.BlockedBy) != 0 {
				t.Errorf("CI wait has reason %q and blockers %v", is.Reason, is.BlockedBy)
			}
		} else if !slices.Equal(is.BlockedBy, []int{blocker.Number}) {
			t.Errorf("#%d blockers = %v, want [%d]", is.Number, is.BlockedBy, blocker.Number)
		}
	}

	s.finishUnselected(nil)
	for _, is := range s.snapshot().Issues {
		if len(is.BlockedBy) != 0 {
			t.Errorf("#%d still lists blockers %v after leaving the selection", is.Number, is.BlockedBy)
		}
	}
}

// A restarted kindling is synced only once its first resync is done and every
// issue that resync queued has been reconciled; a status read before then must
// not pass for the whole picture.
func TestSyncedAfterTheFirstResyncIsReconciled(t *testing.T) {
	s := &Kindling{updates: &selfupdate.Updater{}, sched: sched.New(sched.Options{Order: &backlog.Ranking{}}), cfg: holding(&config.Config{}), status: map[int]status.IssueState{}, running: map[int]*attempt.Job{}}
	one, two := github.Issue{Number: 1}, github.Issue{Number: 2}

	s.reconciled(1)
	if s.snapshot().Synced {
		t.Fatal("synced before the first resync chose anything")
	}

	s.mu.Lock()
	s.awaitFirstSyncLocked([]github.Issue{one, two})
	s.mu.Unlock()
	s.reconciled(1)
	if s.snapshot().Synced {
		t.Fatal("synced with #2 not yet reconciled")
	}
	s.reconciled(2)
	if !s.snapshot().Synced {
		t.Fatal("not synced with every queued issue reconciled")
	}

	s = &Kindling{updates: &selfupdate.Updater{}, sched: sched.New(sched.Options{Order: &backlog.Ranking{}}), cfg: holding(&config.Config{}), status: map[int]status.IssueState{}, running: map[int]*attempt.Job{}}
	s.mu.Lock()
	s.awaitFirstSyncLocked(nil)
	s.mu.Unlock()
	if !s.snapshot().Synced {
		t.Error("a resync that queued nothing leaves kindling unsynced for ever")
	}
}

// A merged issue stays in the session measures after it leaves the work list.
// Repeated observations of the same merged issue must count only once.
func TestStatusKeepsMergedIssueMeasures(t *testing.T) {
	s := &Kindling{updates: &selfupdate.Updater{}, sched: sched.New(sched.Options{Order: &backlog.Ranking{}}), cfg: holding(&config.Config{}), status: map[int]status.IssueState{}}
	o := observe.Observation{
		Facts: decide.Facts{
			Snapshot: issue.Snapshot{
				Issue:  decidetest.OpenIssue(),
				PR:     &github.PR{Number: 70, Merged: true},
				Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.DoneRow(config.RoleImplementer, decidetest.WithCost(4), func(a *ledger.Attempt) { a.Rounds = 1 })}},
			},
		},
	}
	for range 2 {
		s.setStatus(o, decide.Action{Kind: decide.ActNone})
	}
	o.Ledger.Attempts[0].Cost = 100
	delete(s.status, o.Issue.Number)
	want := status.Measures{Merged: 1, Cost: 4, ReachedCheck: 1, PassedFirst: 1, Rounds: 1, FreshStarts: 1}
	if got := s.snapshot().Measures; got != want {
		t.Errorf("measures = %+v, want %+v", got, want)
	}
}
