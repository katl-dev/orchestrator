package control

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (s *Kindling) setBuildCommit(commit string) {
	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	s.built = commit
}

func (f *fixture) closeBeforeFiling() {
	f.edit(func(st *ghState) {
		st.setIssueState(7, "closed", "completed")
		st.Issue.User.Login = "me"
		st.ListGraph = true
		st.update(40, func(i *github.Issue) {
			i.Labels = []github.Label{{Name: labelEpic}}
		})
	})
}

func (f *fixture) reconcileRecovery() error {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
	defer cancel()
	f.s.resync(ctx)
	for f.s.queue.len() > 0 {
		n := nextPriorityIssue(f.t, ctx, f.s)
		if n == 7 {
			return f.reconcileQueued(ctx, n)
		}
		f.s.queue.done(n)
	}
	f.t.Fatal("resync did not queue recovery of #7")
	return nil
}

// Reject recovery that depends on witnessing the merge in memory, repeats
// a draft already filed by key, or ignores a published closing account.
func TestResyncRecoversClosedIssueFilingAfterRestart(t *testing.T) {
	for _, name := range []string{"unfinished", "partially filed"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newFiling(t)
			started := time.Now()
			mergedDesign(f, doneRow(config.RoleImplementer, withHead("h1"), withStarted(started)))
			f.postDrafts(started, leaseDraft())
			reviewDraft := tableDraft()
			f.postReview("h1", followUpAt("a.go", 1, reviewDraft))
			if name == "partially filed" {
				if _, err := f.s.fileDrafts(ctx, 70, 7, note, []draft{leaseDraft()}); err != nil {
					t.Fatal(err)
				}
			}
			f.closeBeforeFiling()

			old := f.s
			if err := old.store.close(); err != nil {
				t.Fatal(err)
			}
			f.s = New(old.config(), old.gh, nil, old.log)
			f.s.ws, f.s.self, f.s.authors, f.s.defaultBranch = old.ws, old.self, old.authors, old.defaultBranch
			lock, _, err := f.s.openStore()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lock.Close() })

			if err := f.reconcileRecovery(); err != nil {
				t.Fatal(err)
			}
			if filed := f.created(); len(filed) != 2 || filed[0].Title != leaseDraft().Title || filed[1].Title != reviewDraft.Title {
				t.Fatalf("filed %+v, want the author and reviewer drafts once each", filed)
			}
			if f.parentOf(100) != 40 || f.parentOf(101) != 40 {
				t.Fatalf("missing filed parents: writes %q", f.state().Writes)
			}
			if closing := f.closings(); len(closing) != 1 || !strings.Contains(closing[0], "#100") || !strings.Contains(closing[0], "#101") {
				t.Fatalf("closing account = %q, want one naming both drafts", closing)
			}

			before := len(f.state().Writes)
			f.s.resync(ctx)
			if f.s.queue.any(func(n int) bool { return n == 7 }, false) || len(f.state().Writes) != before {
				t.Fatalf("resync repeated completed filing: %q", f.state().Writes[before:])
			}
		})
	}
}

// Reject treating a saved closing account as published after its comment
// write fails. Recovery must publish the account without filing again.
func TestResyncPublishesPendingClosingAccount(t *testing.T) {
	f := newFiling(t)
	started := time.Now()
	mergedDesign(f, doneRow(config.RoleImplementer, withHead("h1"), withStarted(started)))
	f.postDrafts(started, leaseDraft())
	f.closeBeforeFiling()
	f.edit(func(st *ghState) { st.FailOn = "POST issues/7/comments" })
	if err := f.reconcileRecovery(); err == nil || len(f.created()) != 1 || len(f.closings()) != 0 {
		t.Fatalf("expected filing with an interrupted closing comment: writes %q", f.state().Writes)
	}
	if err := f.reconcileRecovery(); err != nil {
		t.Fatal(err)
	}
	if f.writes("POST issues") != 1 || len(f.closings()) != 1 {
		t.Fatalf("recovery should publish the saved closing account: writes %q", f.state().Writes)
	}
}

// Reject recovery keyed on issue closure alone.
func TestResyncSkipsClosedIssuesWithoutUnfinishedFiling(t *testing.T) {
	for _, name := range []string{"no PR", "unmerged PR"} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t, "kind/design")
			mergedDesign(f)
			f.closeBeforeFiling()
			switch name {
			case "no PR":
				f.edit(func(st *ghState) { st.PR = nil })
			case "unmerged PR":
				f.edit(func(st *ghState) { st.PR.Merged = false })
			}
			f.s.resync(context.Background())
			if f.s.queue.len() != 0 || len(f.state().Writes) != 0 || len(f.created()) != 0 {
				t.Fatalf("unexpected recovery work: writes %q", f.state().Writes)
			}
		})
	}
}

// Reject requiring an explicitly trusted login for a legacy filing confirmation
// or requeueing the filing after observing completion.
func TestResyncRemembersLegacyFilingAccount(t *testing.T) {
	f := newFiling(t, "kind/design")
	f.s.self = "kindling-bot"
	f.s.trusted = []string{"me"}
	f.s.authors = admittedAuthors(f.s.self, f.s.trusted)
	mergedDesign(f)
	f.closeBeforeFiling()
	f.closingComment(7, f.s.self)

	if err := f.reconcileRecovery(); err != nil {
		t.Fatal(err)
	}
	if len(f.state().Writes) != 0 || len(f.created()) != 0 {
		t.Fatalf("completed filing caused GitHub writes: %q", f.state().Writes)
	}

	f.reopenStore()
	f.s.resync(context.Background())
	if f.s.queue.any(func(n int) bool { return n == 7 }, false) {
		t.Fatal("resync queued a legacy filing account it had already observed")
	}
	if writes := f.state().Writes; len(writes) != 0 {
		t.Fatalf("resync wrote to GitHub after observing completion: %q", writes)
	}
}

// Reject comparison only against the current tree and repeated warnings
// for the same default-branch head.
func TestResyncWarnsOncePerHeadThatNeedsRebuild(t *testing.T) {
	for _, identity := range []string{"revision", "tree"} {
		t.Run(identity, func(t *testing.T) {
			f := priorityFixture(t, labelTask)
			var logs bytes.Buffer
			f.s.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
			f.s.config().Self.Sources = []string{"kindling/"}
			f.s.config().Self.Rebuild = []string{"build kindling", "restart kindling"}
			f.repo.run(f.repo.origin, "commit", "--allow-empty", "-qm", "same build tree")
			built := f.repo.run(f.repo.origin, "rev-parse", "main")
			if identity == "tree" {
				f.s.setBuildCommit("")
				f.s.builtTree = f.repo.run(f.repo.origin, "rev-parse", "main^{tree}")
			} else {
				f.s.setBuildCommit(built)
			}
			first := f.repo.commit("main", map[string]string{"kindling/x.go": "package main\n"}, "update kindling")
			ctx := context.Background()
			const warning = "holds changes under self.sources"

			f.s.resync(ctx)
			f.s.resync(ctx)
			if got := strings.Count(logs.String(), warning); got != 1 {
				t.Errorf("warnings at the first head = %d, want 1, logs %s", got, &logs)
			}
			want := "default branch " + shortSHA(first) + " holds changes under self.sources that this build (" + shortSHA(built) + ") lacks; to run them:\n    build kindling\n    restart kindling"
			if st := f.s.snapshot(); st.Behind != want || st.Build != "" {
				t.Errorf("behind = %q, want %q, build warning = %q", st.Behind, want, st.Build)
			}

			second := f.repo.commit("main", map[string]string{"docs/x.md": "Notes\n"}, "update docs")
			f.s.resync(ctx)
			if got := strings.Count(logs.String(), warning); got != 2 || !strings.Contains(f.s.snapshot().Behind, shortSHA(second)) {
				t.Errorf("new head was not reported once: %s", &logs)
			}

			f.s.setBuildCommit(second)
			f.s.resync(ctx)
			if got := f.s.snapshot().Behind; got != "" || strings.Count(logs.String(), warning) != 2 {
				t.Errorf("up-to-date build reported behind = %q, logs %s", got, &logs)
			}
		})
	}
}

// A wait requires a source change introduced by the blocker's merge. Reject
// spending an attempt on the old build, and a hold that needs the maintainer to
// remove a label once the newer build runs. A packaged tree must work even when
// this check runs before resync.
func TestClosedBlockerAwaitsBuild(t *testing.T) {
	for _, tc := range []struct {
		name, path, identity, warning string
		disabled, wantWait            bool
	}{
		{name: "docs merge", path: "docs/x.md", identity: "revision"},
		{name: "source merge", path: "kindling/x.go", identity: "revision", wantWait: true},
		{name: "source merge with a build tree", path: "kindling/x.go", identity: "tree", wantWait: true},
		{name: "source merge without identity", path: "kindling/x.go", warning: "build carries no identity; the rebuild rule is off"},
		{name: "source merge with an unmatched tree", path: "kindling/x.go", identity: "unmatched", warning: "build tree aaaaaaaaaaaa matches no commit on origin/main; the rebuild rule is off"},
		{name: "source merge with a missing commit", path: "kindling/x.go", identity: "missing", warning: "mirror lacks the build commit aaaaaaaaaaaa; the rebuild rule is off"},
		{name: "source merge with the rule disabled", path: "kindling/x.go", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := Triage{Action: triageExisting, Issue: 9, Reason: "The blocker fixes lease expiry."}
			f, h := replanFixture(t, []string{marshal(t, decision), replanDelivery}, "", "printf delivered > lease.txt")
			var logs bytes.Buffer
			f.s.log = slog.New(slog.NewTextHandler(&logs, nil))
			f.s.config().Self.Sources = []string{"kindling/"}
			f.s.config().Self.Rebuild = []string{"build kindling", "restart kindling"}
			f.seedReplan("", stoppedRow(config.RoleImplementer, Need{Kind: needPrerequisite, Summary: "Expiry is missing."}))
			f.add(github.Issue{Number: 9, Title: "Fix expiry"})
			built := f.repo.run(f.repo.origin, "rev-parse", "main")
			absent := strings.Repeat("a", len(built))
			switch tc.identity {
			case "revision":
				f.s.setBuildCommit(built)
			case "tree":
				f.s.setBuildCommit("")
				f.s.builtTree = f.repo.run(f.repo.origin, "rev-parse", "main^{tree}")
			case "unmatched":
				f.s.setBuildCommit("")
				f.s.builtTree = absent
			case "missing":
				f.s.setBuildCommit(absent)
			default:
				f.s.setBuildCommit("")
			}

			f.replanStep(actTriage)
			f.replanStep(actUnblock)
			f.replanStep(actWait)
			prHead := f.repo.commit(branchName(9), map[string]string{tc.path: "blocker's change\n"}, "deliver blocker")
			f.repo.commit("main", map[string]string{"kindling/unrelated.go": "package main\n"}, "update kindling independently")
			f.repo.run(f.repo.origin, "merge", "--no-ff", "-q", "-m", "merge blocker", branchName(9))
			merged := f.repo.run(f.repo.origin, "rev-parse", "main")
			f.edit(func(st *ghState) {
				st.update(9, func(i *github.Issue) { i.State = "closed" })
				pr := openPR(prHead, false)
				pr.Number, pr.Head.Ref, pr.State = 71, branchName(9), "closed"
				pr.Merged, pr.MergeCommitSHA = true, merged
				st.OtherPRs = []github.PR{*pr}
			})
			if tc.disabled {
				f.s.config().Self.Sources = nil
			}

			if tc.wantWait {
				before := f.outcomes()
				for range 2 {
					f.replanStep(actWait)
					assertNoStatements(t, f)
					assertNotHeld(t, f)
					assertOutcomes(t, f, before)
					if len(h.specs) != 1 || !f.s.awaitingBuild[7] {
						t.Fatalf("waiting for a build: ledger %q, want %q; statements %q, labels %q, model calls %d",
							f.outcomes(), before, f.statements(), f.labels(), len(h.specs))
					}
				}
				f.s.setBuildCommit(merged)
			}
			f.replanStep(actImplement)
			assertNotHeld(t, f)
			if len(h.specs) != 2 || f.state().PR == nil {
				t.Errorf("author did not deliver after the blocker closed: ledger %q, labels %q, model calls %d", f.outcomes(), f.labels(), len(h.specs))
			}
			if err := f.s.checkBuild(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := f.s.snapshot().Build; got != tc.warning {
				t.Errorf("build status = %q, want %q", got, tc.warning)
			}
			if tc.warning != "" {
				if strings.Count(logs.String(), tc.warning) != 1 || !strings.Contains(logs.String(), `level=WARN msg="`+tc.warning+`"`) {
					t.Errorf("want one warning %q, logs %s", tc.warning, &logs)
				}
			} else if strings.Contains(logs.String(), "the rebuild rule is off") {
				t.Errorf("unexpected build warning: %s", &logs)
			}
		})
	}
}

// Reject reading priority only over REST, letting a label override the field,
// taking priority from a label on an issue with no field value, and treating
// p3 as unprioritised when ordering, inheriting or selecting.
func TestResyncRanksByIssuePriorityField(t *testing.T) {
	f := priorityFixture(t)
	for _, tc := range []struct {
		number int
		option string
		labels []string
	}{
		{8, "", []string{labelTask}},
		{9, "unknown", []string{labelTask, "priority/p0"}},
		{10, "p3", []string{"kind/design"}},
		{11, "", []string{labelTask}},
		{12, "p2", []string{labelTask}},
		{13, "p1", []string{labelTask, "priority/p0"}},
		{14, "", []string{labelTask, "priority/p1"}},
		{15, "p0", []string{labelTask}},
		{16, "p3", []string{labelTask}},
	} {
		i := labelled(tc.number, tc.labels...)
		if tc.option != "" {
			i.FieldValues = fakePriorityValue(tc.option)
		}
		f.add(i)
	}
	f.edit(func(st *ghState) { st.Edges = map[int][]int{16: {11}} })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.s.resync(ctx)
	want := []int{15, 13, 12, 11, 10, 8, 9, 14}
	var got []int
	for f.s.queue.len() > 0 {
		n := nextPriorityIssue(t, ctx, f.s)
		f.s.queue.done(n)
		got = append(got, n)
	}
	if !slices.Equal(got, want) {
		t.Errorf("resync queues %v, want %v", got, want)
	}
}

// Reject per-waiter reports, divergent waiting reasons, and clearing a stall
// during a window review or keeping it after a selected task gets a pull
// request. The fake also records every GitHub mutation.
func TestResyncReportsStalledSelection(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.add(labelled(25, labelTask))
	f.add(labelled(30, labelTask))
	f.add(labelled(13, labelTask, "kindling/skip"))
	f.edit(func(st *ghState) { st.Edges = map[int][]int{7: {13}, 25: {13}, 30: {13}} })

	ctx := context.Background()
	f.s.resync(ctx)
	st := f.s.snapshot()
	if !st.Stalled || len(st.DeadEnds) != 1 || st.DeadEnds[0].Number != 13 ||
		!slices.Equal(st.DeadEnds[0].Holds, []int{7, 25, 30}) {
		t.Fatalf("stalled = %v, dead ends = %+v, want #13 holding #7, #25 and #30", st.Stalled, st.DeadEnds)
	}

	f.s.mu.Lock()
	f.s.window = &job{Kind: "window-review", Started: time.Now()}
	f.s.mu.Unlock()
	withReview := f.s.snapshot()
	if !withReview.Stalled {
		t.Error("window review cleared the stalled selection")
	}
	if jobs := withReview.SlotlessJobs; len(jobs) != 1 || jobs[0].Number != 0 || jobs[0].Kind != "window-review" {
		t.Errorf("jobs without a slot = %+v, want the window review", jobs)
	}
	f.s.mu.Lock()
	f.s.window = nil
	f.s.mu.Unlock()

	for _, n := range []int{7, 25, 30} {
		k := slices.IndexFunc(st.Issues, func(i IssueState) bool { return i.Number == n })
		if k < 0 || !strings.Contains(st.Issues[k].Reason, "not worked: carries `kindling/skip`") {
			t.Errorf("status for #%d lacks its blocker's reason: %+v", n, st.Issues)
		}
	}

	f.edit(func(st *ghState) {
		pr := *openPR("h1", true)
		pr.Head.Ref = branchName(25)
		st.OtherPRs = []github.PR{pr}
	})
	f.s.resync(ctx)
	if st := f.s.snapshot(); st.Stalled {
		t.Error("selection is stalled with an open PR on #25")
	}
	if writes := f.state().Writes; len(writes) != 0 {
		t.Errorf("resync wrote to GitHub: %v", writes)
	}
}

// Reject a foreign head with a matching ref clearing an issue's blocked
// state or queueing recovery for an unrelated closed issue.
func TestResyncIgnoresForeignWorkBranches(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.add(labelled(13, labelTask, "kindling/skip"))
	f.add(github.Issue{Number: 25, State: "closed", Labels: []github.Label{{Name: labelTask}}})
	f.edit(func(st *ghState) {
		st.Edges = map[int][]int{7: {13}}
		pr := *openPR("h1", true)
		pr.Head.Ref = branchName(7)
		pr.Head.Repo = new(struct {
			FullName string `json:"full_name"`
		}{FullName: "x/r"})
		merged := pr
		merged.Number, merged.State, merged.Merged = 71, "closed", true
		merged.Head.Ref = branchName(25)
		st.OtherPRs = []github.PR{pr, merged}
	})
	f.s.resync(context.Background())
	if st := f.s.snapshot(); !st.Stalled || len(st.DeadEnds) != 1 || st.DeadEnds[0].Number != 13 {
		t.Errorf("foreign PR cleared the stall: %+v", st.DeadEnds)
	}
	if f.s.queue.len() != 0 {
		t.Error("foreign PR queued delivery or recovery work")
	}
}

// Reject replacing the last complete report with an incomplete resync.
func TestResyncKeepsReportWhenLineageUnreadable(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.add(labelled(13, "kindling/skip"))
	f.edit(func(st *ghState) { st.Edges = map[int][]int{7: {13}} })
	ctx := context.Background()
	f.s.resync(ctx)
	before := f.s.snapshot()
	if !before.Stalled || len(before.DeadEnds) != 1 {
		t.Fatalf("initial report: stalled = %v, dead ends = %+v", before.Stalled, before.DeadEnds)
	}

	f.edit(func(st *ghState) {
		st.Edges = nil
		st.Parents = map[int]int{7: 99} // the fake has no issue 99 to read
	})
	f.s.resync(ctx)
	after := f.s.snapshot()
	if after.Stalled != before.Stalled || !reflect.DeepEqual(after.DeadEnds, before.DeadEnds) {
		t.Errorf("incomplete resync replaced report: stalled = %v, dead ends = %+v", after.Stalled, after.DeadEnds)
	}
}

// Reject reporting the cycle without spelling out its dependency edges.
func TestResyncSpellsOutDependencyCycle(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.add(labelled(3, labelTask))
	f.add(labelled(5, labelTask))
	f.edit(func(st *ghState) { st.Edges = map[int][]int{3: {5}, 5: {7}, 7: {3}} })

	f.s.resync(context.Background())
	st := f.s.snapshot()
	const want = "#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3"
	if len(st.Cycles) != 1 || st.Cycles[0].Text != want || !slices.Equal(st.Cycles[0].Members, []int{3, 5, 7}) {
		t.Errorf("cycles = %+v, want %q", st.Cycles, want)
	}
}

// A resync must not reconcile a ready issue that nothing it reads has changed
// since its last reconcile, which spends a GitHub read per issue per poll. It
// must still reconcile one that changed, one with a pull request, whose checks
// and reviews do not move the issue, and every issue at the sweep.
func TestResyncReconcilesOnlyWhatChanged(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.s.config().Slots = 0 // reconcile only asks for a slot
	base := time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC)
	f.edit(func(st *ghState) { st.Issue.UpdatedAt = base })
	f.add(github.Issue{Number: 11, Labels: []github.Label{{Name: labelTask}}, UpdatedAt: base})
	f.add(github.Issue{Number: 12, Labels: []github.Label{{Name: labelTask}}, UpdatedAt: base})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resync := func() []int {
		t.Helper()
		f.s.resync(ctx)
		var got []int
		for f.s.queue.len() > 0 {
			n := nextPriorityIssue(t, ctx, f.s)
			if err := f.s.reconcileListed(ctx, n); err != nil {
				t.Fatalf("reconcile #%d: %v", n, err)
			}
			f.s.queue.done(n)
			got = append(got, n)
		}
		slices.Sort(got)
		return got
	}

	first := resync()
	unchanged := resync()
	f.edit(func(st *ghState) { st.update(11, func(i *github.Issue) { i.UpdatedAt = base.Add(time.Minute) }) })
	changed := resync()
	f.edit(func(st *ghState) {
		pr := *openPR("h1", true)
		pr.Head.Ref = branchName(12)
		st.OtherPRs = append(st.OtherPRs, pr)
	})
	// Queued only: reconciling the pull request would take steps on it.
	f.s.resync(ctx)
	var withPR []int
	for f.s.queue.len() > 0 {
		n := nextPriorityIssue(t, ctx, f.s)
		f.s.queue.done(n)
		withPR = append(withPR, n)
	}
	f.s.swept = time.Now().Add(-sweepInterval)
	swept := resync()

	if !slices.Equal(first, []int{7, 11, 12}) {
		t.Errorf("first resync reconciled %v, want every ready issue", first)
	}
	if len(unchanged) != 0 {
		t.Errorf("an unchanged resync reconciled %v, want none", unchanged)
	}
	if !slices.Equal(changed, []int{11}) {
		t.Errorf("after #11 changed the resync reconciled %v, want [11]", changed)
	}
	if !slices.Equal(withPR, []int{12}) {
		t.Errorf("after #12 opened a pull request the resync queued %v, want [12]", withPR)
	}
	if !slices.Contains(swept, 7) || !slices.Contains(swept, 11) {
		t.Errorf("the sweep reconciled %v, want every ready issue", swept)
	}
}

// Reject polling unchanged holds, and skipping work after the input to a hold
// changes, a pull request disappears, or a sweep fails.
func TestResyncSkipsUnchangedHeldIssue(t *testing.T) {
	f := priorityFixture(t, labelTask, labelActionNeeded)
	f.s.config().Slots = 0
	f.addOpenPR()
	base := time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC)
	f.add(github.Issue{Number: 12, Labels: labelsNamed(labelTask), UpdatedAt: base})
	f.edit(func(st *ghState) {
		st.Issue.UpdatedAt = base
		pr := *openPR("h1", true)
		pr.Number = 71
		pr.Head.Ref = branchName(12)
		st.OtherPRs = []github.PR{pr}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resync := func(step string, want ...int) error {
		t.Helper()
		f.s.resync(ctx)
		var queued []int
		for f.s.queue.len() > 0 {
			n := nextPriorityIssue(t, ctx, f.s)
			f.s.queue.done(n)
			queued = append(queued, n)
		}
		slices.Sort(queued)
		want = append(want, 12) // Observe the unheld PR in the queue without reconciling it.
		if !slices.Equal(queued, want) {
			t.Fatalf("%s: resync queued %v, want %v", step, queued, want)
		}
		if !slices.Contains(queued, 7) {
			return nil
		}
		err := f.s.reconcileListed(ctx, 7)
		// A release queues its own follow-up. Isolate the next poll from it.
		if f.s.queue.len() > 0 {
			n := nextPriorityIssue(t, ctx, f.s)
			f.s.queue.done(n)
			if n != 7 {
				t.Fatalf("%s: reconcile unexpectedly queued #%d", step, n)
			}
		}
		return err
	}
	check := func(step string, want ...int) {
		t.Helper()
		if err := resync(step, want...); err != nil {
			t.Fatalf("%s: reconcile #7: %v", step, err)
		}
	}

	check("initial hold on issue", 7)
	check("hold display settles", 7)
	check("unchanged issue hold")
	f.edit(func(st *ghState) {
		st.Issue.Labels = labelsNamed(labelTask, labelActionNeeded, "area/runner")
		st.Issue.UpdatedAt = base.Add(time.Minute)
	})
	check("issue labels changed during hold", 7)
	check("unchanged issue after label change")
	f.edit(func(st *ghState) {
		st.Issue.Labels = labelsNamed(labelTask, "area/runner")
		st.Issue.UpdatedAt = base.Add(2 * time.Minute)
	})
	check("issue hold removed", 7)
	if !f.state().PR.HasLabel("area/runner") {
		t.Fatal("issue label was not mirrored to the pull request on release")
	}

	f.edit(func(st *ghState) { st.PR.Labels = labelsNamed(labelActionNeeded) })
	check("hold on pull request only", 7)
	check("unchanged pull request hold")
	f.removePRLabel(labelActionNeeded)
	check("pull request hold removed", 7)
	f.edit(func(st *ghState) { st.PR.Labels = labelsNamed(labelActionNeeded) })
	check("hold on pull request reapplied", 7)
	check("unchanged reapplied pull request hold")
	f.edit(func(st *ghState) { st.PR = nil })
	check("held pull request disappeared from the listing", 7)

	f.s.config().Issues.Labels = nil
	f.edit(func(st *ghState) {
		st.Issue.Type = typed(typeEpic)
		st.Issue.SubIssues.Total = 1
		st.Issue.Labels = labelsNamed(labelEpic, labelActionNeeded)
		st.Issue.UpdatedAt = base.Add(3 * time.Minute)
	})
	check("initial hold on parent", 7)
	check("unchanged parent hold")
	f.s.swept = time.Now().Add(-sweepInterval)
	check("sweep of unchanged hold", 7)

	f.s.swept = time.Now().Add(-sweepInterval)
	f.edit(func(st *ghState) { st.FailOn = "GET issues/7" })
	if err := resync("failed sweep of unchanged hold", 7); err == nil || !strings.Contains(err.Error(), "GET repos/o/r/issues/7: HTTP 500") {
		t.Fatalf("reconcile #7: %v, want HTTP 500 on issue read", err)
	}
	check("retry of failed held pass", 7)
	check("unchanged after retry")
}

// Reject recording the held fingerprint from a pass that finds the job still
// running, which leaves the issue unqueued until the sweep if the job fails.
func TestResyncRetriesHeldIssueAfterJobFails(t *testing.T) {
	f := priorityFixture(t, labelTask)
	f.addOpenPR()
	base := time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC)
	f.edit(func(st *ghState) { st.Issue.UpdatedAt = base })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	poll := func(step string) int {
		t.Helper()
		f.s.resync(ctx)
		if got := f.s.queue.len(); got != 1 {
			t.Fatalf("%s: resync queued %d issues, want 1", step, got)
		}
		n := nextPriorityIssue(t, ctx, f.s)
		if n != 7 {
			t.Fatalf("%s: dequeued issue #%d, want #7", step, n)
		}
		return n
	}
	reconcile := func(step string) {
		t.Helper()
		if err := f.s.reconcileListed(ctx, poll(step)); err != nil {
			t.Fatalf("%s: reconcile #7: %v", step, err)
		}
	}

	// Run the initial sweep, then drain without taking steps on the unheld PR.
	f.s.queue.done(poll("initial sweep"))
	st := f.state()
	allowFailure := make(chan struct{})
	finish := sync.OnceFunc(func() { close(allowFailure) })
	t.Cleanup(finish)
	if err := f.s.startFree(ctx, observed{issue: st.Issue, pr: st.PR}, action{kind: actRebase}, "rebase", func(context.Context) error {
		<-allowFailure
		return errors.New("rebase failed")
	}); err != nil {
		t.Fatal(err)
	}

	f.edit(func(st *ghState) {
		st.Issue.Labels = labelsNamed(labelTask, labelActionNeeded)
		st.Issue.UpdatedAt = base.Add(time.Minute)
	})
	reconcile("held while job runs")
	assertOutcomes(t, f, "")

	finish()
	f.s.jobs.Wait()
	if got := f.s.queue.len(); got != 0 {
		t.Fatalf("failed job queued %d issues, want none", got)
	}
	reconcile("first poll after job fails")
	assertOutcomes(t, f, "escalated")

	f.removeLabel(labelActionNeeded)
	f.edit(func(st *ghState) { st.Issue.UpdatedAt = base.Add(2 * time.Minute) })
	reconcile("hold removed")
	assertOutcomes(t, f, "escalated released")
}

// Better-ranked issues can return to the queue faster than a pass clears them,
// since every poll queues each pull request again. Reject handing out by rank
// alone, which then never reaches the rest: the first sync never ends, so
// status waits for ever.
func TestFirstSyncEndsWhileBetterRankedIssuesKeepReturning(t *testing.T) {
	f := priorityFixture(t, labelTask)
	for _, n := range []int{11, 12} {
		f.add(github.Issue{Number: n, Labels: []github.Label{{Name: labelTask}}})
	}
	f.edit(func(st *ghState) {
		pr := *openPR("h1", true)
		pr.Head.Ref = branchName(12)
		st.OtherPRs = append(st.OtherPRs, pr)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A poll lands during every reconcile.
	pass := func() int {
		n := nextPriorityIssue(t, ctx, f.s)
		f.s.resync(ctx)
		f.s.queue.done(n)
		f.s.reconciled(n)
		return n
	}

	f.s.resync(ctx)
	var first []int
	for range 3 {
		if f.s.snapshot().Synced {
			t.Fatalf("synced after reconciling only %v", first)
		}
		first = append(first, pass())
	}

	if !f.s.snapshot().Synced {
		t.Fatalf("not synced after a pass for each of the 3 issues; reconciled %v", first)
	}
	if first[0] != 12 {
		t.Errorf("reconciled %v, want the best-ranked issue, #12, first", first)
	}
	if n := pass(); n != 12 {
		t.Errorf("after the first sync #%d came next, want rank order to put #12 first", n)
	}
}

// drain empties the queue and records each issue as reconciled with nothing
// changed, as a successful pass does.
func (f *fixture) drain() {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
	defer cancel()
	for f.s.queue.len() > 0 {
		n := nextPriorityIssue(f.t, ctx, f.s)
		f.s.seen[n] = f.s.listed[n]
		f.s.queue.done(n)
	}
}

// A merge someone else made, such as the merge queue's, changes nothing a
// resync reads of the issue. Reject queueing by fingerprint alone, which
// leaves the issue open until the sweep.
func TestResyncQueuesAnOpenIssueWhosePullRequestMerged(t *testing.T) {
	queued := func(f *fixture) bool {
		f.s.resync(context.Background())
		f.drain()
		f.s.resync(context.Background())
		return f.s.queue.any(func(n int) bool { return n == 7 }, false)
	}
	// TrackPR keeps the merged pull request out of the open list.
	listed := func(st *ghState) { st.Issue.User.Login, st.ListGraph, st.TrackPR = "me", true, true }

	f := newFiling(t, "kindling")
	mergedDesign(f)
	f.edit(listed)
	if !queued(f) {
		t.Error("an open issue with a merged pull request was not queued")
	}

	// The first filing fixture already made this test parallel.
	f = newSerialFiling(t, "kindling")
	f.edit(listed)
	f.s.resync(context.Background())
	if !f.s.queue.any(func(n int) bool { return n == 7 }, false) {
		t.Fatal("the issue is not selected, so the fixture shows nothing")
	}
	if queued(f) {
		t.Error("an unchanged issue with no pull request was queued")
	}
}

// Reject treating the first read as a move, which would resync twice at
// start, and comparing with a head other than the last one read.
func TestDefaultBranchMovedComparesWithTheLastRead(t *testing.T) {
	f := newFiling(t)
	ctx := context.Background()
	f.head(redHead)
	first := f.s.defaultBranchMoved(ctx)
	if again := f.s.defaultBranchMoved(ctx); first || again {
		t.Error("an unchanged head was reported as moved")
	}
	f.head(newerHead)
	if !f.s.defaultBranchMoved(ctx) {
		t.Error("a new head was not reported as moved")
	}
	if f.s.defaultBranchMoved(ctx) {
		t.Error("the new head was reported as moved twice")
	}
}

// Reject retrying without end, which hammers GitHub on a permanent failure,
// and retrying into a spent rate limit.
func TestFailedReconcileIsRetriedSoonAFewTimes(t *testing.T) {
	old := retryDelays
	retryDelays = []time.Duration{2 * time.Millisecond, 2 * time.Millisecond}
	t.Cleanup(func() { retryDelays = old })
	f := newSerialFiling(t)
	retried := func(n int, err error) bool {
		f.s.retrySoon(n, err)
		time.Sleep(50 * time.Millisecond)
		queued := f.s.queue.any(func(q int) bool { return q == n }, false)
		f.drain()
		return queued
	}
	failure := errors.New("not yet recorded")

	first := retried(7, failure)
	if second := retried(7, failure); !first || !second {
		t.Error("a failed reconcile was not queued again")
	}
	if retried(7, failure) {
		t.Error("a third failure was retried before the resync")
	}
	if retried(8, &github.ErrRateLimited{}) {
		t.Error("a spent rate limit was retried")
	}
}
