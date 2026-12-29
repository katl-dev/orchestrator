package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/architecturereview"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

const (
	controlIssue = 17
	windowConfig = `
[paths]
code = ["**/*.go"]
[spread]
window = 4
stride = 2
together_count = 2
test_count = 2
gain_count = 2
group_count = 2
`
)

// spreadGitHub holds the standing issues and the merges into the branch.
type spreadGitHub struct {
	*fakeRepository
	issues   map[int]github.Issue
	branches map[string][]github.PR
	closing  map[int][]github.PR
	history  []github.PR
	unsynced bool
}

func (g *spreadGitHub) HasResynced() bool { return !g.unsynced }

func (g *spreadGitHub) Issue(_ context.Context, n int) (github.Issue, error) {
	issue, ok := g.issues[n]
	if !ok {
		return github.Issue{}, github.ErrNotFound
	}
	return issue, nil
}

func (g *spreadGitHub) OpenIssues() []github.Issue { return nil }

func (g *spreadGitHub) MergeHistory(context.Context, string, []string) ([]github.PR, error) {
	return g.history, nil
}

func (g *spreadGitHub) BranchPullRequests(_ context.Context, branch string) ([]github.PR, error) {
	return g.branches[branch], nil
}

func (g *spreadGitHub) ClosingPullRequests(_ context.Context, n int) ([]github.PR, error) {
	return g.closing[n], nil
}

func (g *spreadGitHub) closeIssue(n int) {
	issue := g.issues[n]
	issue.State, issue.UpdatedAt = "CLOSED", issue.UpdatedAt.Add(time.Minute)
	g.issues[n] = issue
}

// windowFiler gives every correction its own open issue, once per draft.
type windowFiler struct {
	github  *spreadGitHub
	calls   int
	filed   map[string]int
	state   filing.SpreadState
	failure error // Returned after the write, as when its response is lost.
}

func (w *windowFiler) FileSpread(_ context.Context, source int, _ github.Issue, review filing.SpreadReview) (map[string]filing.SpreadOutcome, time.Duration, error) {
	w.calls++
	if source != controlIssue || !review.Evidence.Window {
		return nil, 0, fmt.Errorf("window filed from #%d", source)
	}
	outcomes := make(map[string]filing.SpreadOutcome)
	for _, answer := range review.Answers {
		for _, c := range answer.Candidates {
			outcome := filing.SpreadOutcome{State: filing.SpreadLeft}
			if answer.Decision == "issue" && w.state != "" {
				outcome.State = w.state
			} else if answer.Decision == "issue" {
				key := review.ID + answer.Candidates[0].Candidate
				if w.filed[key] == 0 {
					w.filed[key] = 100 + len(w.filed)
					w.github.issues[w.filed[key]] = github.Issue{Number: w.filed[key], State: "OPEN", UpdatedAt: time.Unix(1, 0)}
				}
				outcome = filing.SpreadOutcome{State: filing.SpreadFiled, Issue: w.filed[key]}
			}
			outcomes[c.Candidate] = outcome
		}
	}
	return outcomes, 0, w.failure
}

type windowFixture struct {
	*reviewFixture
	github  *spreadGitHub
	filer   *windowFiler
	spreads spreadController
	levels  func(end int) []spread.Signal
	top     int             // The newest commit. Commit 1 is the root.
	reads   map[string]int  // By mode.
	ends    map[string]bool // Window ends measured without selected keys.
	restart bool            // Rebuild the process state before every pass.
}

func commitID(n int) string { return fmt.Sprintf("%040x", n) }

func commitNumber(id string) (n int) {
	_, _ = fmt.Sscanf(id, "%x", &n)
	return n
}

func setupWindow(t *testing.T, levels func(end int) []spread.Signal) *windowFixture {
	t.Helper()
	agents := reviewAgents()
	agents.Roles[roles.ArchitectureRole] = agents.Roles[reviewer]
	f := &windowFixture{
		reviewFixture: setupReviewWithAgents(t, agents, windowConfig), levels: levels,
		reads: make(map[string]int), ends: make(map[string]bool),
	}
	f.github = &spreadGitHub{
		fakeRepository: f.repo, issues: make(map[int]github.Issue),
		branches: make(map[string][]github.PR), closing: make(map[int][]github.PR),
	}
	f.filer = &windowFiler{github: f.github, filed: make(map[string]int)}
	checkpoint, err := control.Read(t.Context(), f.store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint.Issue.Checkpoint(f.now, controlIssue)
	if err := checkpoint.Save(t.Context(), f.store, "", "test control issue"); err != nil {
		t.Fatal(err)
	}
	f.newProcess()
	return f
}

// newProcess drops everything a restart loses, including posted demand.
func (f *windowFixture) newProcess() {
	f.leases = f.newLeases()
	f.reviews.leases = f.leases
	f.spreads = newSpreadController(f.store, f.leases, f.budget, f.github, f.github, spreadMaterial{true}, f.filer)
	f.spreads.now = func() time.Time { return f.now }
}

func (f *windowFixture) advance(top int) {
	f.t.Helper()
	f.top = top
	if err := f.store.RecordTarget([]byte(fixtureTarget+windowConfig), commitID(top)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *windowFixture) windowPass() {
	f.t.Helper()
	if f.restart {
		f.newProcess()
	}
	if _, err := f.spreads.reconcile(f.t.Context(), controlplane.SpreadKey); err != nil {
		f.t.Fatal(err)
	}
}

func (f *windowFixture) record() spreadRecord {
	f.t.Helper()
	var record spreadRecord
	var row gateCheckRow
	if err := row.load(f.t.Context(), f.store, controlplane.SpreadKey, &record); err != nil {
		f.t.Fatal(err)
	}
	return record
}

// settle runs passes and mechanical reads until neither has work left. It
// offers no agent slot, so a judgment stays queued.
func (f *windowFixture) settle() {
	f.t.Helper()
	for range 60 {
		before, err := f.store.Get(f.t.Context(), controlplane.SpreadKey)
		if err != nil {
			f.t.Fatal(err)
		}
		f.windowPass()
		read := false
		for _, lease := range f.syncReport(controlplane.SyncReport{SupportsStructuralSpread: true}).Granted {
			f.runRead(lease)
			read = true
		}
		after, err := f.store.Get(f.t.Context(), controlplane.SpreadKey)
		if err != nil {
			f.t.Fatal(err)
		}
		if !read && before.Revision == after.Revision {
			return
		}
	}
	f.t.Fatalf("spread did not settle: %+v", f.record())
}

func (f *windowFixture) runRead(lease controlplane.LeaseGrant) {
	f.t.Helper()
	inputs, ok := lease.Inputs.(controlplane.SpreadInputs)
	if !ok {
		f.t.Fatalf("model lease granted without a slot: %+v", lease)
	}
	read := inputs.Request
	f.reads[read.Mode]++
	value, err := f.measure(read)
	if err != nil {
		f.t.Fatal(err)
	}
	data, err := json.Marshal(value)
	if err != nil {
		f.t.Fatal(err)
	}
	report := read.Result(data)
	f.syncReport(controlplane.SyncReport{Attempts: []controlplane.AttemptReport{{
		ID: lease.ID, Generation: lease.Generation,
		Result: &controlplane.AttemptResult{Kind: controlplane.KindSpread, Outcome: measures.OutcomeDone, Spread: &report},
	}}})
}

func windowSteps(end, count int) []gitdiff.FirstParentStep {
	var steps []gitdiff.FirstParentStep
	for n := end - count + 1; n <= end; n++ {
		steps = append(steps, gitdiff.FirstParentStep{Commit: commitID(n), Parent: commitID(n - 1)})
	}
	return steps
}

// measure stands in for the runner's mirror. It refuses the bounds that the
// runner refuses.
func (f *windowFixture) measure(read spreadread.Request) (any, error) {
	end, window := commitNumber(read.End), read.Settings.Window
	switch read.Mode {
	case spreadread.History:
		var result spreadread.HistoryResult
		for n := end; n > max(0, end-read.Limit); n-- {
			step := gitdiff.FirstParentStep{Commit: commitID(n)}
			if n > 1 {
				step.Parent = commitID(n - 1)
			}
			result.Steps, result.Next = append(result.Steps, step), step.Parent
		}
		return result, nil
	case spreadread.Window:
		if end-window < 1 {
			return nil, fmt.Errorf("window at %d has too little history", end)
		}
		result := spreadread.WindowResult{Steps: windowSteps(end, window), Files: map[spread.Class]spread.Distribution{spread.Code: {Median: 1, P90: 3}}}
		signals := f.levels(end)
		if len(read.Keys) == 0 {
			f.ends[read.End] = true
			result.Signals = signals
			return result, nil
		}
		for _, key := range read.Keys {
			i := slices.IndexFunc(signals, func(s spread.Signal) bool { return s.Key == key })
			if i < 0 {
				return nil, fmt.Errorf("unknown key %+v", key)
			}
			result.Signals = append(result.Signals, signals[i])
			result.Findings = append(result.Findings, spreadread.PinFinding(spread.Finding{Revision: read.End, Key: key}))
			result.Evidence = append(result.Evidence, spread.WindowEvidence{
				Count: signals[i].Count, Threshold: signals[i].Threshold,
				Changes: []spread.ChangeEvidence{{ID: "1", Commit: commitID(end)}, {ID: "2", Commit: commitID(end - 1)}},
			})
		}
		return result, nil
	case spreadread.Comparison:
		base, finding := commitNumber(read.Base), commitNumber(read.Finding.Revision)
		if end-base <= window || finding > base || end-finding >= read.Limit {
			return nil, fmt.Errorf("comparison bounds %d..%d do not hold the finding %d", base, end, finding)
		}
		support := spreadread.ComparisonSupport{Measure: []int{0}, Affected: []int{0}}
		return spreadread.ComparisonResult{
			Before: windowSteps(base, window), After: windowSteps(end, window), BeforeSupport: support, AfterSupport: support,
			Comparison: spread.Comparison{
				Before: spread.ComparisonSide{End: read.Base, Support: 4}, After: spread.ComparisonSide{End: read.End, Support: 1},
			},
		}, nil
	}
	return nil, fmt.Errorf("unexpected spread read %q", read.Mode)
}

func (f *windowFixture) judgments() []controlplane.AttemptRecord {
	f.t.Helper()
	attempts, err := f.store.Attempts(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return slices.DeleteFunc(attempts, func(a controlplane.AttemptRecord) bool { return a.Role != roles.ArchitectureRole })
}

func (f *windowFixture) judgment(end int) controlplane.LeaseGrant {
	f.t.Helper()
	g := f.grant(roles.ArchitectureRole, 1)
	attempt := f.requireState(g, measures.StateOpen)
	if g.WorkItem != controlplane.SpreadWindowItem(commitID(end)) || g.StartHead != commitID(end) || attempt.WritesBranch ||
		!slices.Equal(attempt.Charged, []int{controlIssue}) || !g.ResultContext.Architecture.Window ||
		len(g.Files[spread.ReviewEvidenceFile]) == 0 {
		f.t.Fatalf("judgment of %d = %+v", end, g)
	}
	return g
}

func (f *windowFixture) answerWindow(g controlplane.LeaseGrant, answer func(id string) roles.SpreadAnswer) {
	f.t.Helper()
	var answers []roles.SpreadAnswer
	for _, c := range g.ResultContext.Architecture.Candidates {
		answers = append(answers, answer(c.ID))
	}
	f.endReview(g, rolestest.Architecture(map[string]any{"status": "done", "summary": nil, "instances": nil, "spread_answers": answers}))
}

func windowIssue(id string) roles.SpreadAnswer {
	return spreadCorrection("Give the option one owner", spread.Candidate{ID: id})
}

func wideSignal(path string, count int) spread.Signal {
	return spread.Signal{
		Key:   spread.Key{Measure: spread.TestMaintenance, Class: spread.Tests, Path: path},
		Count: count, Threshold: 4, Support: []int{2, 3},
	}
}

func steady(count int) func(int) []spread.Signal {
	return func(int) []spread.Signal { return []spread.Signal{wideSignal("a_test.go", count)} }
}

// Rejects starting before a full window exists, skipping a missed stride or
// spending a model turn when nothing qualifies.
func TestSpreadWindowsFollowFirstParentStrides(t *testing.T) {
	f := setupWindow(t, steady(3))
	f.advance(4)
	f.settle()
	if len(f.ends) != 0 {
		t.Fatalf("measured %v before a full window", f.ends)
	}
	f.advance(6)
	f.settle()
	if got := f.record(); got.Cursor != commitID(6) || got.Sequence != 4 || len(got.Summaries) != 1 {
		t.Fatalf("initial evaluation = %+v", got)
	}
	f.advance(13)
	f.settle()
	record := f.record()
	if record.Cursor != commitID(12) || record.Sequence != 10 || len(record.Summaries) != 4 {
		t.Fatalf("missed strides = cursor %s, sequence %d, %d summaries", record.Cursor, record.Sequence, len(record.Summaries))
	}
	for i, end := range []int{6, 8, 10, 12} {
		if summary := record.Summaries[commitID(end)]; summary.Sequence != 4+2*i || summary.First != commitID(end-3) || summary.Files[spread.Code] != [2]int{1, 3} {
			t.Errorf("summary at %d = %+v", end, summary)
		}
	}
	// A repeated event measures and posts nothing.
	windows := f.reads[spreadread.Window]
	f.store.Requeue(controlplane.SpreadKey)
	f.settle()
	f.noGrant()
	if f.reads[spreadread.Window] != windows || len(f.judgments()) != 0 {
		t.Fatalf("a duplicate event caused %d reads and %d judgments", f.reads[spreadread.Window]-windows, len(f.judgments()))
	}
}

// Rejects advancing the cursor past a rewritten branch without reporting it.
func TestSpreadWindowReportsLostCursor(t *testing.T) {
	f := setupWindow(t, steady(3))
	f.advance(6)
	f.settle()
	var row gateCheckRow
	var record spreadRecord
	if err := row.load(t.Context(), f.store, controlplane.SpreadKey, &record); err != nil {
		t.Fatal(err)
	}
	record.Cursor = commitID(1000)
	record.Chain.Commits = []string{record.Cursor, commitID(999)}
	if err := row.write(t.Context(), f.store, row.phase, &record); err != nil {
		t.Fatal(err)
	}
	f.advance(9)
	f.settle()
	if got := f.record(); got.Cursor != commitID(9) || !got.Summaries[commitID(9)].Gap || len(got.Summaries) != 2 {
		t.Fatalf("rewritten branch = %+v", got)
	}
}

// Every pass starts a new process, so demand is lost before each grant and
// each checkpoint is resumed. A second grant, a repeated filing or an answer
// lost between its boundaries fails this test.
func TestSpreadJudgmentSurvivesRestarts(t *testing.T) {
	f := setupWindow(t, steady(4))
	f.restart = true
	f.github.history = []github.PR{{Number: 51, HeadRef: Branch(5), BaseRef: "trunk", MergeOID: commitID(6), Merged: true, MergedAt: time.Now()}}
	f.advance(6)
	f.github.unsynced = true
	f.settle()
	if got := f.record(); got.Pending == nil || got.Pending.End != commitID(6) || got.Cursor != commitID(6) {
		t.Fatalf("selection was not reserved: %+v", got)
	}
	f.noGrant() // Matching issues cannot be offered yet.
	f.github.unsynced = false
	f.settle()
	g := f.judgment(6)
	if !strings.Contains(string(g.Files[spread.ReviewEvidenceFile]), `"PR":51`) {
		t.Fatalf("evidence lost its pull request: %s", g.Files[spread.ReviewEvidenceFile])
	}
	f.settle()
	f.noGrant()
	f.answerWindow(g, windowIssue)

	// The issue exists, but the process ends before the outcome is saved.
	f.filer.failure = errors.New("response lost")
	f.newProcess()
	if _, err := f.spreads.reconcile(t.Context(), controlplane.SpreadKey); err == nil {
		t.Fatal("the lost filing response was accepted")
	}
	f.requireState(g, measures.StateSettled)
	if record := f.record(); record.Pending == nil || !record.Pending.Judged || len(record.Corrections) != 0 {
		t.Fatalf("answers were not saved before filing: %+v", record.Pending)
	}
	f.filer.failure = nil
	f.settle()
	record := f.record()
	summary := record.Summaries[commitID(6)]
	id := spreadKeyID(wideSignal("a_test.go", 0).Key)
	if record.Pending != nil || len(f.filer.filed) != 1 || f.filer.calls != 2 || summary.Attempt != g.ID ||
		summary.Outcomes[id].Issue != 100 || len(summary.Answers) != 1 || record.Dispositions[id].Issue != 100 {
		t.Fatalf("settled review = %+v, filed %v", summary, f.filer.filed)
	}

	// The open issue covers the key at later ends, at any level.
	f.levels = steady(40)
	f.advance(12)
	f.settle()
	f.noGrant()
	if got := f.record(); got.Cursor != commitID(12) || len(f.judgments()) != 1 {
		t.Fatalf("standing issue did not cover its key: %+v", got)
	}
}

// Rejects granting an expired end again, and retrying its key before a full
// window of fresh changes.
func TestSpreadExpiredJudgmentSpendsItsCrossing(t *testing.T) {
	f := setupWindow(t, steady(4))
	f.advance(6)
	f.settle()
	g := f.judgment(6)
	if expired, err := f.store.ExpireAttempt(t.Context(), g.ID); err != nil || !expired {
		t.Fatal(expired, err)
	}
	f.settle()
	f.noGrant()
	if summary := f.record().Summaries[commitID(6)]; summary.Failure == "" || summary.Attempt != g.ID || summary.Settled.IsZero() {
		t.Fatalf("lost judgment is not visible: %+v", summary)
	}
	f.advance(9)
	f.settle()
	f.noGrant()
	f.advance(10)
	f.settle()
	f.judgment(10)
	if got := len(f.judgments()); got != 2 {
		t.Fatalf("%d judgments, want one for each selected end", got)
	}
}

// Rejects asking again below 150% of a level left alone, or after a refusal
// that filed nothing.
func TestSpreadRevisitsAtItsLevel(t *testing.T) {
	for _, state := range []filing.SpreadState{filing.SpreadLeft, filing.SpreadRefused, filing.SpreadCapped} {
		t.Run(string(state), func(t *testing.T) {
			f := setupWindow(t, steady(4))
			f.filer.state = state
			f.advance(6)
			f.settle()
			answer := windowIssue
			if state == filing.SpreadLeft {
				answer = spreadLeave
			}
			f.answerWindow(f.judgment(6), answer)
			f.settle()
			f.levels = steady(5)
			f.advance(8)
			f.settle()
			f.noGrant()
			id := spreadKeyID(wideSignal("a_test.go", 0).Key)
			if got := f.record(); got.Cursor != commitID(8) || got.Summaries[commitID(6)].Outcomes[id].State != state || len(got.Corrections) != 0 {
				t.Fatalf("unfiled answer = %+v", got)
			}
			f.levels = steady(6)
			f.advance(10)
			f.settle()
			f.judgment(10)
		})
	}
}

// Rejects a review of more than five keys, and dropping the overflow or
// starting its review before the first one settles.
func TestSpreadDefersExcessKeys(t *testing.T) {
	f := setupWindow(t, func(int) []spread.Signal {
		var signals []spread.Signal
		for i := range 7 {
			signals = append(signals, wideSignal(fmt.Sprintf("%d_test.go", i), 4+i))
		}
		return signals
	})
	f.advance(6)
	f.settle()
	first := f.judgment(6)
	if got := f.record().Summaries[commitID(6)]; len(got.Selected) != 5 || got.Deferred != 2 {
		t.Fatalf("selection = %d keys, %d deferred", len(got.Selected), got.Deferred)
	}
	f.advance(8)
	f.settle()
	if got := f.record(); got.Cursor != commitID(6) {
		t.Fatalf("a later end passed the pending review: %s", got.Cursor)
	}
	f.answerWindow(first, spreadLeave)
	f.settle()
	second := f.judgment(8)
	if got := second.ResultContext.Architecture.Candidates; len(got) != 2 {
		t.Fatalf("overflow review has %d candidates, want 2", len(got))
	}
}

func (f *windowFixture) fileCorrection() {
	f.t.Helper()
	f.advance(6)
	f.settle()
	f.answerWindow(f.judgment(6), windowIssue)
	f.settle()
}

func (f *windowFixture) correction() trackedCorrection {
	f.t.Helper()
	record := f.record()
	if len(record.Corrections) != 1 {
		f.t.Fatalf("corrections = %+v", record.Corrections)
	}
	for _, c := range record.Corrections {
		return c
	}
	panic("unreachable")
}

func mergedInto(pr, commit int) github.PR {
	return github.PR{Number: pr, Merged: true, State: "MERGED", BaseRef: "trunk", MergeOID: commitID(commit)}
}

// Rejects counting only one signal, including a correcting merge in either
// window, and reviewing the key again before the later window is all fresh.
func TestSpreadCorrectionComparesFreshWindow(t *testing.T) {
	f := setupWindow(t, steady(4))
	f.restart = true
	f.fileCorrection()
	f.github.branches[Branch(100)] = []github.PR{mergedInto(60, 8), mergedInto(59, 3)}
	f.github.closing[100] = []github.PR{mergedInto(61, 10), {Number: 62, State: "OPEN", BaseRef: "trunk"}}
	f.github.closeIssue(100)
	f.advance(11)
	f.settle()
	if c := f.correction(); c.State != correctionFilling || c.Have != 1 || c.Want != 4 ||
		c.First != commitID(8) || c.Last != commitID(10) || !slices.Equal(c.PullRequests, []int{60, 61}) {
		t.Fatalf("filling correction = %+v", c)
	}
	f.noGrant()

	f.advance(14)
	f.settle()
	c := f.correction()
	if c.State != correctionCompared || c.Result == nil || c.Result.Before.End != commitID(7) || c.Result.After.End != commitID(14) ||
		c.Result.Before.Support != 4 || c.Result.After.Whole.Cost.Attempts.Total != 4 || c.Settled.IsZero() {
		t.Fatalf("compared correction = %+v", c)
	}
	// The cursor passes the ends at 12, whose window holds the last merge,
	// and asks again at 14.
	f.judgment(14)
	if got := len(f.judgments()); got != 2 || f.reads[spreadread.Comparison] != 1 {
		t.Fatalf("%d judgments and %d comparisons", got, f.reads[spreadread.Comparison])
	}
}

// Rejects taking an unrelated close for a correction, or calling a merge
// missing before the branch has been observed again.
func TestSpreadCorrectionWithoutMergeEvidence(t *testing.T) {
	t.Run("closed", func(t *testing.T) {
		f := setupWindow(t, steady(4))
		f.fileCorrection()
		release := mergedInto(60, 8)
		release.BaseRef = "release/1"
		f.github.branches[Branch(100)] = []github.PR{release}
		f.github.closeIssue(100)
		f.advance(8)
		f.settle()
		if c := f.correction(); c.State != correctionUnmatched {
			t.Fatalf("closed issue = %+v", c)
		}
		f.noGrant()
		f.levels = steady(6)
		f.advance(10)
		f.settle()
		f.judgment(10)
	})
	t.Run("design", func(t *testing.T) {
		f := setupWindow(t, steady(4))
		f.fileCorrection()
		design := f.github.issues[100]
		design.Labels = map[string]github.Attribution{"design": {}}
		f.github.issues[100] = design
		f.github.branches[Branch(100)] = []github.PR{mergedInto(60, 8)}
		f.github.closeIssue(100)
		f.levels = steady(40)
		f.advance(14)
		f.settle()
		f.noGrant()
		if c := f.correction(); c.State != correctionOpen || c.Detail == "" || f.reads[spreadread.Comparison] != 0 {
			t.Fatalf("a design merge ended the coverage: %+v", c)
		}
	})
	t.Run("absent", func(t *testing.T) {
		f := setupWindow(t, steady(4))
		f.fileCorrection()
		f.github.closing[100] = []github.PR{mergedInto(60, 500)}
		f.github.closeIssue(100)
		f.now = f.now.Add(time.Hour)
		f.settle()
		if c := f.correction(); c.State != correctionAwaiting {
			t.Fatalf("unobserved merge = %+v", c)
		}
		f.now = f.now.Add(time.Hour)
		f.advance(8)
		f.settle()
		if c := f.correction(); c.State != correctionMissing || c.Detail == "" {
			t.Fatalf("absent merge = %+v", c)
		}
	})
}

// Rejects losing the corrections filed from merged pull requests, or
// comparing one whose original finding was never recorded.
func TestSpreadFollowsHeadCorrections(t *testing.T) {
	f := setupWindow(t, steady(3))
	f.advance(9)
	f.settle()
	pin := spreadread.PinFinding(spread.Finding{
		Revision: commitID(6), Head: spread.RepeatedEdit, Key: spread.Key{Measure: spread.HeadRepeatSupport, Path: "a_test.go"},
	})
	merge := &spreadMerge{
		Active: map[string]architectureCitation{"now": {Round: 1, Candidate: "then"}, "lost": {Round: 1, Candidate: "unpinned"}, "left": {Round: 1, Candidate: "refused"}},
		Filed: map[int]map[string]spreadFilingOutcome{1: {
			"then":     {SpreadOutcome: filing.SpreadOutcome{State: filing.SpreadFiled, Issue: 70}},
			"unpinned": {SpreadOutcome: filing.SpreadOutcome{State: filing.SpreadCovered, Issue: 71}},
			"refused":  {SpreadOutcome: filing.SpreadOutcome{State: filing.SpreadRefused}},
		}},
		Findings: map[string]*spreadread.PinnedFinding{"now": &pin},
	}
	f.github.issues[70] = github.Issue{Number: 70, State: "CLOSED"}
	f.github.branches[Branch(70)] = []github.PR{mergedInto(80, 8)}
	for range 2 {
		if err := f.reviews.recordHeadCorrections(t.Context(), 42, merge); err != nil {
			t.Fatal(err)
		}
	}
	f.advance(12)
	f.settle()
	record := f.record()
	now, lost := record.Corrections["head:42:now"], record.Corrections["head:42:lost"]
	if len(record.Corrections) != 2 || now.State != correctionCompared || now.SourcePR != 42 ||
		now.Result.Before.End != commitID(7) || now.Result.After.End != commitID(12) || lost.State != correctionMissing {
		t.Fatalf("head corrections = %+v", record.Corrections)
	}
}

// Rejects a review that can never be prepared holding back every later end,
// and spending its crossing on an outage shorter than the limit.
func TestSpreadUnpreparedReviewFailsAfterLimit(t *testing.T) {
	f := setupWindow(t, steady(4))
	f.spreads.material = fakeMaterial(true) // Cannot admit open issues.
	pass := func() {
		if _, err := f.spreads.reconcile(t.Context(), controlplane.SpreadKey); err == nil {
			t.Fatal("the review was prepared")
		}
	}
	f.advance(6)
	for f.record().Pending == nil || f.reads[spreadread.Window] < 2 {
		f.windowPass()
		for _, lease := range f.syncReport(controlplane.SyncReport{SupportsStructuralSpread: true}).Granted {
			f.runRead(lease)
		}
	}
	pass()
	f.now = f.now.Add(spreadPrepareLimit - time.Minute)
	pass()
	if got := f.record(); got.Pending == nil || got.Pending.Problem == "" {
		t.Fatalf("failing preparation is not visible: %+v", got.Pending)
	}
	f.now = f.now.Add(time.Minute)
	f.windowPass()
	if got := f.record(); got.Pending != nil || got.Summaries[commitID(6)].Failure == "" || len(f.judgments()) != 0 {
		t.Fatalf("unprepared review = %+v", got)
	}
}

// Rejects making a pull request's own review wait for a stalled window.
func TestStalledSpreadWindowHoldsNoPullRequest(t *testing.T) {
	f := setupWindow(t, steady(4))
	f.repo.prs[0].HeadOID, f.repo.prs[0].BaseOID = strings.Repeat("a", 40), strings.Repeat("b", 40)
	f.reviews.material = spreadMaterial{true}
	f.advance(6)
	f.settle()
	window := f.judgment(6)
	f.advance(8)
	f.settle()

	f.reviewPass()
	f.measureSpread(3, repeatedTimeout)
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.endReview(g, noReviewFindings)
	f.requireState(window, measures.StateOpen)
	if got := f.record(); got.Pending == nil || got.Cursor != commitID(6) {
		t.Fatalf("window did not stay stalled: %+v", got)
	}
}

// Rejects losing or repeating a GitHub create across a restart, and filing a
// window's correction anywhere but under its own source.
func TestSpreadWindowFilesThroughIntake(t *testing.T) {
	f := setupWindow(t, steady(4))
	api := f.useRealFiler()
	real := f.reviewFixture.filer.(architecturereview.SpreadFiler)
	f.advance(6)
	f.settle()
	f.answerWindow(f.judgment(6), windowIssue)
	for range 2 {
		f.newProcess()
		f.spreads.filer = lostReply{real}
		if _, err := f.spreads.reconcile(t.Context(), controlplane.SpreadKey); err == nil {
			t.Fatal("the lost filing response was accepted")
		}
	}
	f.newProcess()
	f.spreads.filer = real
	f.windowPass()
	record := f.record()
	api.Mu.Lock()
	defer api.Mu.Unlock()
	if len(api.Created) != 1 || record.Pending != nil || len(record.Corrections) != 1 {
		t.Fatalf("created %+v, record %+v", api.Created, record)
	}
	posted := api.Created[0]
	if !strings.Contains(posted.Body, fmt.Sprintf("Filed from #%d.", controlIssue)) || !strings.Contains(posted.Body, "**Done when:**") {
		t.Fatalf("window correction = %+v", posted)
	}
	for _, c := range record.Corrections {
		if c.Issue != posted.Number {
			t.Fatalf("standing issue = #%d, want #%d", c.Issue, posted.Number)
		}
	}
}

type lostReply struct{ architecturereview.SpreadFiler }

func (l lostReply) FileSpread(ctx context.Context, source int, home github.Issue, review filing.SpreadReview) (map[string]filing.SpreadOutcome, time.Duration, error) {
	if _, _, err := l.SpreadFiler.FileSpread(ctx, source, home, review); err != nil {
		return nil, 0, err
	}
	return nil, 0, errors.New("response lost")
}
