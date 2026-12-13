package control

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// updateFixture is a kindling one merge behind the default branch. Builds
// report the commits asked for and answer with result.
func updateFixture(t *testing.T, result error) (f *fixture, head string, built *[]string) {
	t.Helper()
	f = priorityFixture(t, labelTask)
	f.s.config().Self.Sources, f.s.config().Self.Update = []string{"kindling/"}, true
	f.s.setBuildCommit(f.repo.run(f.repo.origin, "rev-parse", "main"))
	head = f.repo.commit("main", map[string]string{"kindling/x.go": "package main\n"}, "update kindling")
	built = new([]string)
	f.s.buildUpdate = func(_ context.Context, commit string) (string, error) {
		*built = append(*built, commit)
		return "/nix/store/new/bin/kindling", result
	}
	return f, head, built
}

func (f *fixture) checkBuild() {
	f.t.Helper()
	if err := f.s.checkBuild(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// Reject aborting rebuild observation or skipping later blockers after a deletion.
func TestObserveRebuildSkipsDeletedBlocker(t *testing.T) {
	f, merged, _ := updateFixture(t, nil)
	grant := Attempt{Role: roleKindling, Outcome: outcomeDeferred, Blockers: []int{32}}
	o := observed{ledger: Ledger{Attempts: []Attempt{grant}}}
	ctx := context.Background()
	need, err := f.s.observeRebuild(ctx, o)
	if need != nil || err != nil {
		t.Fatalf("rebuild need = %+v, error = %v, want neither", need, err)
	}

	f.add(github.Issue{Number: 39, State: "closed"})
	f.edit(func(st *ghState) {
		pr := openPR(merged, false)
		pr.Head.Ref, pr.State = branchName(39), "closed"
		pr.Merged, pr.MergeCommitSHA = true, merged
		st.OtherPRs = []github.PR{*pr}
	})
	o.ledger.Attempts[0].Blockers = []int{32, 39}
	need, err = f.s.observeRebuild(ctx, o)
	if err != nil || need == nil || need.blocker != 39 || need.merged != merged {
		t.Fatalf("rebuild need = %+v, error = %v, want the merge for #39", need, err)
	}
}

// Reject draining for every merge while jobs run, and never switching unless
// an issue asks for it.
func TestUpdateWaitsUntilItIsDue(t *testing.T) {
	for _, tc := range []struct {
		name string
		due  func(*Kindling)
		want bool
	}{
		{"jobs run and nothing waits", func(*Kindling) {}, false},
		{"an issue waits for the build", func(s *Kindling) { s.awaitingBuild[9] = true }, true},
		{"no job runs", func(s *Kindling) { delete(s.running, 8) }, true},
		{"the interval has passed", func(s *Kindling) { s.started = time.Now().Add(-updateInterval) }, true},
		{"updates are off", func(s *Kindling) { s.config().Self.Update = false; delete(s.running, 8) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, head, built := updateFixture(t, nil)
			f.s.running[8] = &job{Kind: "implement"}
			tc.due(f.s)

			f.checkBuild()
			f.s.jobs.Wait()

			if got := f.s.Next() != ""; got != tc.want || f.s.snapshot().Draining != tc.want {
				t.Fatalf("switching = %v, draining = %v, want %v", got, f.s.snapshot().Draining, tc.want)
			}
			if tc.want && (len(*built) != 1 || (*built)[0] != head) {
				t.Errorf("built %q, want only %s", *built, head)
			}
		})
	}
}

// Reject a failed build that stops the running kindling, hides its failure or
// is repeated on every poll.
func TestFailedUpdateKeepsRunning(t *testing.T) {
	f, _, built := updateFixture(t, errors.New("start-up check: unknown settings"))

	for range 2 {
		f.checkBuild()
		f.s.jobs.Wait()
	}

	st := f.s.snapshot()
	if st.Draining || f.s.Next() != "" || len(*built) != 1 {
		t.Fatalf("draining = %v, next = %q, builds = %d; want one build and no switch", st.Draining, f.s.Next(), len(*built))
	}
	if !strings.Contains(st.Behind, "unknown settings") {
		t.Errorf("status hides the failure: %q", st.Behind)
	}

	f.s.updateFailed = time.Now().Add(-updateRetry)
	f.checkBuild()
	f.s.jobs.Wait()
	if len(*built) != 2 {
		t.Errorf("builds = %d, want a retry once the delay has passed", len(*built))
	}
}

// Reject a stop that comes back up on the newer build, before or during its
// drain, and one that waits for a build to finish.
func TestStopAbandonsUpdate(t *testing.T) {
	f, _, _ := updateFixture(t, nil)
	f.checkBuild()
	f.s.jobs.Wait()
	f.s.Stop()
	if next := f.s.Next(); next != "" {
		t.Errorf("a stop during the drain switches to %s", next)
	}

	f, _, _ = updateFixture(t, nil)
	building := make(chan struct{})
	f.s.buildUpdate = func(ctx context.Context, _ string) (string, error) {
		close(building)
		<-ctx.Done()
		return "", ctx.Err()
	}
	f.checkBuild()
	<-building
	f.s.Stop()
	done := make(chan struct{})
	go func() { f.s.jobs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop waited for the build")
	}
	if next := f.s.Next(); next != "" {
		t.Errorf("a stop during the build switches to %s", next)
	}
}
