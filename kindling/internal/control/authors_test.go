package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/nits"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// fakeTree is a worktree with no checkout or shell.
type fakeTree struct {
	unloadable string // what prepare reports
	staged     []bool // each shell load
}

func (*fakeTree) Dir() string   { return "" }
func (*fakeTree) EnvID() string { return "env" }

func (t *fakeTree) Shell(_ context.Context, staged bool) (string, error) {
	t.staged = append(t.staged, staged)
	return "", nil
}

func (t *fakeTree) Prepare(context.Context) (string, error) { return t.unloadable, nil }

func (*fakeTree) Check(context.Context, []string, bool) (bool, string, error) { return true, "", nil }

func (*fakeTree) Provides(string) bool { return false }

func (*fakeTree) Install(context.Context) (string, error) { return "", nil }

func (*fakeTree) Refresh(context.Context) (string, error) { return "", nil }

// Reject losing the brief of a job suspended before state was keyed, which
// would hand its agent one rebuilt from whatever CI shows now.
func TestResumeReadsAnOlderSuspendedBrief(t *testing.T) {
	var old issue.SuspendedJob
	if err := json.Unmarshal([]byte(`{"kind":"fix","work":"w","head":"h","brief":"original","attempts":[]}`), &old); err != nil {
		t.Fatal(err)
	}
	j := &attempt.Job{Issue: 7}
	j.Adopt(&old)

	var brief string
	if !(&attempt.Runner{}).Context(j).Resume(issue.BriefState, &brief) || brief != "original" {
		t.Fatalf("resumed brief = %q, want the suspended record's", brief)
	}
}

// Reject reporting success, or staging a push, when the review that restoring
// a head would carry is no longer recorded.
func TestRestoreNitsWithoutItsReviewStagesNothing(t *testing.T) {
	f := newFixture(t)
	o := issue.Snapshot{Issue: openIssue(), PR: openPR("edited", true)}
	o.Ledger.Attempts = []ledger.Attempt{{Nit: true, From: "approved", Head: "edited", Outcome: ledger.OutcomeDone}}
	update, err := f.s.restoreNits.Run(t.Context(), nil, o)
	if err != nil {
		t.Fatal(err)
	}

	err = f.s.storeUpdate(t.Context(), &attempt.Job{Issue: 7}, update)

	if err == nil || !strings.Contains(err.Error(), "no carried nit review") {
		t.Fatalf("error = %v, want the missing review", err)
	}
	if doc := f.document(); doc.Push != nil || len(doc.Ledger.Attempts) != 0 {
		t.Fatalf("stored push %+v and ledger %+v, want neither", doc.Push, doc.Ledger.Attempts)
	}
}

func nitsUnderTest() (*nits.Job, observed) {
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleImplementer: {Profiles: []string{"two/c/low"}}}}
	get := func() *config.Config { return cfg }
	j := nits.New(get, func() string { return "origin/main" }, &author.Mechanic{Config: get, CanResume: func(string) bool { return true }, Halt: func() error { return nil }}, nitsGit{})
	o := observed{
		Snapshot: issue.Snapshot{
			Issue: openIssue(),
			PR:    openPR("approved", true),
			Review: &issue.Review{
				Findings: []issue.Finding{{Location: ledger.Location{Path: "a.go", Line: 1}, Disposition: reviewpolicy.Nit}},
			},
		},
	}
	return j, o
}

type nitsGit struct{}

func (nitsGit) Sync(context.Context) error { return nil }
func (nitsGit) BranchChanges(context.Context, string, string, []string) ([]string, error) {
	return []string{"a.go"}, nil
}
func (nitsGit) Amend(context.Context, string) (string, error) { return "", nil }
func (nitsGit) Changes(context.Context, string, string, []string) ([]string, error) {
	return nil, nil
}

// Reject dropping the nits of a resumed job because the shell its predecessor
// was working in no longer loads, which abandons the edit it had started.
func TestResumedNitsKeepWorkingWithoutTheShell(t *testing.T) {
	for _, resuming := range []bool{false, true} {
		j, o := nitsUnderTest()
		c := &fakeContext{
			resuming: resuming, tree: &fakeTree{unloadable: "broken"},
			ask: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) { return jobs.Reply{}, jobs.ErrSuspended },
		}

		update, err := j.Run(t.Context(), c, o.Snapshot)

		if resuming && (len(c.turns) != 1 || update != nil || !errors.Is(err, jobs.ErrSuspended)) {
			t.Errorf("resumed: %d turns, update %+v, err %v; want the agent asked again", len(c.turns), update, err)
		}
		if !resuming && (len(c.turns) != 0 || update == nil || err != nil) {
			t.Errorf("fresh: %d turns, update %+v; want the nits dropped", len(c.turns), update)
		}
	}
}

// Reject recording dropped nits for a kindling that was told to stop, which
// records the stop as the nits' failure.
func TestStoppedNitsStoreNothing(t *testing.T) {
	j, o := nitsUnderTest()
	ctx, cancel := context.WithCancel(t.Context())
	c := &fakeContext{ask: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		cancel()
		return jobs.Reply{}, context.Canceled
	}}

	update, err := j.Run(ctx, c, o.Snapshot)

	if update != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("update %+v, err %v; want only the stop", update, err)
	}
}

// Reject running the turns after a replayed shell reload in the shell the new
// process started with, which lacks the tools the agent was told it has.
func TestReplayedReloadRestoresTheShell(t *testing.T) {
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleResolver: {Profiles: []string{"two/c/low"}}}}
	m := &author.Mechanic{Config: func() *config.Config { return cfg }, CanResume: func(string) bool { return true }, Halt: func() error { return nil }}
	c := &fakeContext{ask: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		return jobs.Reply{Result: json.RawMessage(`{"status":"done"}`), Progress: &issue.RoundProgress{Max: 1, ReloadedResult: new("reloaded")}}, nil
	}}
	tree := &fakeTree{}

	rec, _, err := m.Attempt(t.Context(), fakeSlot{c}, issue.Snapshot{Issue: openIssue()}, tree, author.Task{
		Role: config.RoleResolver, Check: func() (bool, string, error) { return true, "", nil },
	})

	if err != nil || rec.Outcome != ledger.OutcomeDone {
		t.Fatalf("attempt = %+v, %v", rec, err)
	}
	if len(tree.staged) != 1 || !tree.staged[0] {
		t.Errorf("shell loads = %v, want the tree the next commit would hold", tree.staged)
	}
}

type sessionlessHarness struct{ *scriptedReviewer }

func (h sessionlessHarness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	return h.scriptedReviewer.Decode(stream, func(e agent.Event) error {
		if e.Kind == agent.EventSession {
			return nil
		}
		return emit(e)
	})
}

// Reject losing the session of a resumed turn whose harness does not name it
// again, which starts the next turn without what the agent knows.
func TestReplyKeepsTheResumedSession(t *testing.T) {
	f := newFiling(t, "kind/design")
	f.s.setSlots(1)
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "c"}}
	f.fakeDelivery(sessionlessHarness{&scriptedReviewer{results: []string{`{"status":"done"}`}}})
	f.initStore()
	j := &attempt.Job{Issue: 7, Slotted: true}
	run := f.s.attempts.Context(j)
	ctx := t.Context()
	work, err := run.Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}

	var reply jobs.Reply
	err = run.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		rec := attemptRow(config.RoleDesigner, withProfile(interruptedProfile), withStarted(time.Now()))
		reply, err = slot.Ask(ctx, work, &rec, jobs.Turn{Text: "go on", Session: "s0"})
		return err
	})

	if err != nil || reply.Session != "s0" {
		t.Fatalf("reply = %+v, %v; want the resumed session", reply, err)
	}
}

// Reject a reload that fails to load replacing the shell the agent has been
// working in with the base's, which drops the tools it declared earlier.
func TestBrokenReloadKeepsTheShell(t *testing.T) {
	f := newFixture(t)
	f.fakeDelivery(deliveryHarness{})
	ctx := t.Context()
	work, err := f.s.attempts.Context(&attempt.Job{Issue: 7}).Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	setting := func() string { return work.(*attempt.Tree).Env().Vars["SHELL_SETTING"] }
	write(t, "updated-shell")(work.Dir())
	if report, err := work.Shell(ctx, true); report != "" || err != nil || setting() != "new" {
		t.Fatalf("load the updated shell: %q %s %v", setting(), report, err)
	}
	write(t, "broken-shell")(work.Dir())

	report, err := work.Shell(ctx, true)

	if report == "" || err != nil || setting() != "new" {
		t.Errorf("setting = %q after report %q, err %v; want the updated shell kept with a report", setting(), report, err)
	}
}
