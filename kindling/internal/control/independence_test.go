package control

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// independenceConfig declares families that do not follow harness boundaries.
func independenceConfig() (map[string]config.Model, map[string]config.RoleSpec) {
	models := map[string]config.Model{
		"one/a": {Family: "x"}, "one/b": {Family: "y"},
		"two/c": {Family: "x"}, "two/d": {Family: "y"},
	}
	judges := config.RoleSpec{Profiles: []string{"one/a/low", "one/b/low"}}
	return models, map[string]config.RoleSpec{config.RoleReviewer: judges, config.RoleRechecker: judges}
}

// judged reconciles once with a free slot and returns the job reconcile
// started and the profile it handed that job.
func judged(f *fixture) (job, profile string) {
	f.t.Helper()
	started := make(chan [2]string, 1)
	record := func(job string) func(context.Context, observed, string) error {
		return func(_ context.Context, _ observed, profile string) error {
			started <- [2]string{job, profile}
			return nil
		}
	}
	f.s.review, f.s.recheck = record("review"), record("recheck")
	f.s.cfg.Slots = 1
	f.must()
	select {
	case got := <-started:
		return got[0], got[1]
	case <-time.After(10 * time.Second):
		f.t.Fatalf("no job started; ledger %q", f.outcomes())
		return "", ""
	}
}

// The roles that judge a head differ in family from the attempt that wrote it,
// not from whoever first wrote the change. The writer shares the first
// candidate's family, so both following rewrites back to the implementer and
// starting the first profile are rejected, as is counting a failed attempt.
func TestJudgesDifferFromTheHeadsWriter(t *testing.T) {
	for _, writer := range []string{config.RoleResolver, config.RoleFixer} {
		for _, judge := range []string{"review", "recheck"} {
			t.Run(writer+" "+judge, func(t *testing.T) {
				f := newFixture(t)
				f.s.cfg.Models, f.s.cfg.Roles = independenceConfig()
				head := f.approvedPR(write(t, "file.txt"))
				f.edit(func(st *ghState) { st.Comments = map[int][]github.Comment{} })
				// A recheck needs a review of the head this one rewrote.
				if judge == "recheck" {
					f.approve("h1")
				}
				f.record(
					Attempt{Role: config.RoleImplementer, Profile: "two/d/low", Outcome: outcomeDone, Head: "h1"},
					Attempt{Role: writer, Profile: "two/c/low", Outcome: outcomeDone, From: "h1", Head: head},
					Attempt{Role: config.RoleFixer, Profile: "two/d/low", Outcome: outcomeChecksFailed, From: head, Head: head},
				)
				if job, profile := judged(f); job != judge || profile != "one/b/low" {
					t.Errorf("started %s on %s, want %s on one/b/low", job, profile, judge)
				}
			})
		}
	}
}

// A crash between pushing a model's revision and recording its attempt leaves
// the writer known, while a head someone else pushed has none.
func TestWriterSurvivesACrashAfterThePush(t *testing.T) {
	f := newFixture(t)
	f.s.cfg.Models, f.s.cfg.Roles = independenceConfig()
	old := f.approvedPR(write(t, "file.txt"))
	f.edit(func(st *ghState) { st.Comments = map[int][]github.Comment{} })

	ctx := context.Background()
	if err := f.s.ws.sync(ctx); err != nil {
		t.Fatal(err)
	}
	work, err := f.s.ws.checkout(ctx, 7, old)
	if err != nil {
		t.Fatal(err)
	}
	write(t, "revision.txt")(work)
	head, err := f.s.ws.commit(ctx, work, "revise")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.push(ctx, 7, work, old, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	f.edit(func(st *ghState) { st.PR.Head.SHA = head })

	if job, profile := judged(f); job != "review" || profile != "one/b/low" {
		t.Errorf("started %s on %s, want review on one/b/low", job, profile)
	}
	l, err := readLedger(f.state().Comments[7], "me")
	if err != nil {
		t.Fatal(err)
	}
	if got := l.writer("pushed by the maintainer"); got != nil {
		t.Errorf("writer of an unrecorded head = %q", *got)
	}
}

// An author whose model alias is gone holds the issue once, and nothing judges
// the head.
func TestRemovedAuthorAliasIsHandedOver(t *testing.T) {
	f := newFixture(t)
	f.s.cfg.Models, f.s.cfg.Roles = independenceConfig()
	head := f.approvedPR(write(t, "file.txt"))
	// Leave the head unreviewed, written by a profile no longer configured.
	f.edit(func(st *ghState) { st.Comments = map[int][]github.Comment{} })
	f.record(Attempt{Role: config.RoleImplementer, Profile: "gone/e/low", Outcome: outcomeDone, Head: head})
	if got := f.next(); got.kind != actReview {
		t.Fatalf("next = %v (%s), want review", got.kind, got.reason)
	}

	f.must()
	f.must()
	f.must()
	if len(f.statements()) != 1 || !slices.Equal(f.labels(), []string{labelActionNeeded}) || f.outcomes() != "done escalated" {
		t.Fatalf("%d statements, labels %q, ledger %q", len(f.statements()), f.labels(), f.outcomes())
	}
	if st := f.ledger()[1].Statement; st.Category != categoryInstallation {
		t.Errorf("statement %+v, want an installation hold", st)
	}
	// No job started or waited for a slot, and no verdict was posted.
	if len(f.s.running) != 0 || len(f.s.waiting) != 0 || len(f.state().Comments[70]) != 0 {
		t.Errorf("running %v, waiting %v, PR comments %v", f.s.running, f.s.waiting, f.state().Comments[70])
	}
}
