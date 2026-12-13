package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/queue"
	"github.com/katl-dev/orchestrator/review"
	_ "modernc.org/sqlite"
)

const (
	issueNumber = 7
	defaultHead = "1111111111111111111111111111111111111111"
	botAccount  = 99
)

type fakeRepository struct {
	state, cachedState              string
	liveLabels                      map[string]github.Attribution
	cacheMissing                    bool
	prs                             []github.PR
	issueReads, prReads, freshReads int
	closes                          int
	closeError                      error
	branch                          string
	moves                           int
}

func (g *fakeRepository) Issue(_ context.Context, n int) (github.Issue, error) {
	g.issueReads++
	if g.cachedState != "" {
		return github.Issue{Number: n, State: g.cachedState}, nil
	}
	return github.Issue{Number: n, State: g.state}, nil
}

func (g *fakeRepository) KnownIssue(ctx context.Context, n int) (github.Issue, error) {
	if g.cacheMissing {
		return github.Issue{}, github.ErrNotFound
	}
	return g.Issue(ctx, n)
}

func (g *fakeRepository) RefreshIssue(_ context.Context, n int) (github.Issue, error) {
	g.freshReads++
	return github.Issue{Number: n, State: g.state, Labels: g.liveLabels}, nil
}

func (g *fakeRepository) InvalidateIssue(int) { g.cachedState = "" }

func (g *fakeRepository) BranchPullRequests(context.Context, string) ([]github.PR, error) {
	g.prReads++
	return g.prs, nil
}

func (*fakeRepository) AppAccountID(context.Context) (int64, error) { return botAccount, nil }

func (g *fakeRepository) CloseIssue(context.Context, int) error {
	g.state = "CLOSED"
	g.closes++
	return g.closeError
}

func (g *fakeRepository) BranchHead(context.Context, string) (string, error) {
	return g.branch, nil
}

func (g *fakeRepository) UpdateBranch(_ context.Context, branch, before, after string) error {
	want := g.branch
	if want == "" {
		want = strings.Repeat("0", 40)
	}
	if branch != Branch(issueNumber) || before != want {
		return errors.New("unexpected branch compare")
	}
	g.branch = after
	g.moves++
	return nil
}

type fakeMaterial bool

func (m fakeMaterial) IssueMaterial(context.Context, int, string) (admission.Material, error) {
	return admission.Material{Admitted: bool(m)}, nil
}

func (fakeMaterial) PRMaterial(context.Context, int, string, string) (admission.Material, error) {
	return admission.Material{}, nil
}

func (m fakeMaterial) HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error) {
	return bool(m), nil
}

type fixture struct {
	t    *testing.T
	key  controlplane.Key
	repo *fakeRepository
	now  time.Time
	reconciler
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := t.Context()
	const target = `
[commands]
check = ["test"]
timeout = "1m"
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
priorities = ["p0"]
area_prefix = "area/"
`
	path := filepath.Join(t.TempDir(), "seter.db")
	if _, err := controlplane.Init(ctx, path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(ctx, path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.RecordTarget([]byte(target), defaultHead); err != nil {
		t.Fatal(err)
	}
	key := controlplane.IssueKey(issueNumber)
	if _, err := store.Write(ctx, key, controlplane.Change{
		Phase: "admitted", Data: json.RawMessage(`{"issue":7}`), Cause: "admitted",
	}); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, key: key, repo: &fakeRepository{state: "OPEN"}, now: time.Now()}
	f.store = store
	f.reconciler = newReconciler(store, f.newLeases(), f.repo, f.repo, fakeMaterial(true))
	return f
}

func (f *fixture) newLeases() *controlplane.Leases {
	return controlplane.NewLeases(f.store, controlplane.LeaseConfig{Now: func() time.Time { return f.now }})
}

func (f *fixture) pass() {
	f.t.Helper()
	if _, err := f.reconcile(f.t.Context(), f.key); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) sync(reports ...controlplane.AttemptReport) controlplane.SyncAnswer {
	f.t.Helper()
	reply, err := f.leases.Sync(f.t.Context(), "worker", controlplane.SyncReport{Attempts: reports})
	if err != nil {
		f.t.Fatal(err)
	}
	return reply
}

func (f *fixture) grant(role string, generation int64) controlplane.LeaseGrant {
	f.t.Helper()
	grants := f.sync().Granted
	if len(grants) != 1 || grants[0].Role != role || grants[0].Generation != generation {
		f.t.Fatalf("grants = %+v, want one %s at generation %d", grants, role, generation)
	}
	return grants[0]
}

func (f *fixture) noGrant() {
	f.t.Helper()
	if grants := f.sync().Granted; len(grants) != 0 {
		f.t.Fatalf("unexpected grants: %+v", grants)
	}
}

func (f *fixture) phase(want Phase) (controlplane.Resource, itemRecord) {
	f.t.Helper()
	row, err := f.store.Get(f.t.Context(), f.key)
	if err != nil || Phase(row.Phase) != want {
		f.t.Fatalf("stored phase = %q, want %q (error %v)", row.Phase, want, err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		f.t.Fatal(err)
	}
	return row, item
}

func harnessResult(t *testing.T) *controlplane.AttemptResult {
	t.Helper()
	stream, err := os.Open("../../agent/fake/testdata/done.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	var result controlplane.AttemptResult
	if err := fake.New("", nil).Decode(nil, stream, func(event agent.Event) error {
		if event.Kind == agent.EventResult {
			result.Body = event.Result
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var envelope struct{ Status measures.Outcome }
	if err := json.Unmarshal(result.Body, &envelope); err != nil {
		t.Fatal(err)
	}
	result.Outcome = envelope.Status
	return &result
}

// A restarted controller must respect a busy grant, settle each result only
// once, and observe a merged PR and a recorded close before acting again.
func TestWorkItemLifecycle(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.pass()
	f.leases = f.newLeases()
	f.pass()
	f.phase(ToPlan)
	plan := f.grant(planner, 1)
	if plan.StartHead != defaultHead {
		t.Fatalf("plan starts at %q, want the default branch commit", plan.StartHead)
	}
	f.leases = f.newLeases()
	f.pass()
	f.phase(AtWork)
	f.noGrant()

	planned := controlplane.AttemptReport{ID: plan.ID, Generation: plan.Generation, Result: harnessResult(t)}
	if reply := f.sync(planned); len(reply.Acknowledged) != 0 {
		t.Fatalf("acknowledged plan before settlement: %v", reply.Acknowledged)
	}
	for range 2 {
		if err := RecordPlan(ctx, f.store, issueNumber, plan.Generation, ""); err != nil {
			t.Fatal(err)
		}
	}
	f.leases = f.newLeases()
	f.pass()
	f.phase(AtWork)
	if reply := f.sync(planned); !slices.Equal(reply.Acknowledged, []string{plan.ID}) || len(reply.Granted) != 0 {
		t.Fatalf("reply after plan settlement = %+v", reply)
	}
	f.pass()
	_, item := f.phase(ToImplement)
	if len(item.Plans) != 1 {
		t.Fatalf("plans after replay = %+v", item.Plans)
	}
	author := f.grant(implementer, 2)
	f.leases = f.newLeases()
	f.pass()
	f.noGrant()
	record, err := f.store.Attempt(ctx, author.ID)
	if err != nil || !record.WritesBranch || record.Branch != Branch(issueNumber) || !slices.Equal(record.Charged, []int{issueNumber}) || record.StartHead != defaultHead {
		t.Fatalf("author record = %+v, error %v", record, err)
	}

	authored := controlplane.AttemptReport{ID: author.ID, Generation: author.Generation, Result: harnessResult(t)}
	f.sync(authored)
	f.repo.prs = []github.PR{
		{Number: 42, HeadOID: "delivered", State: "OPEN"},
		{Number: 41, HeadOID: "other", State: "MERGED", UpdatedAt: f.now},
	}
	f.pass()
	f.leases = f.newLeases()
	f.pass()
	f.phase(WaitChecks)
	f.noGrant()
	for range 2 {
		if err := RecordReview(ctx, f.store, issueNumber, 3, "delivered", review.Approve); err != nil {
			t.Fatal(err)
		}
	}
	row, item := f.phase(WaitChecks)
	facts, err := f.observe(ctx, f.key, item, "", 3, false)
	if err != nil {
		t.Fatal(err)
	}
	facts.ChecksPassed, facts.NitsSettled = true, true
	// Required-check collection belongs to the gate controller. Seed the
	// latest head's results after observing the store and GitHub.
	if err := f.advance(ctx, f.key, row, item, facts, ""); err != nil {
		t.Fatal(err)
	}
	f.phase(ReadyToMerge)
	f.noGrant()
	events, err := f.store.Events(ctx, f.key)
	if err != nil || !slices.ContainsFunc(events, func(e controlplane.Event) bool {
		return e.To == string(ReadyToMerge) && strings.HasPrefix(e.Cause, "rule 15:")
	}) {
		t.Fatalf("missing rule 15 phase event: %+v (error %v)", events, err)
	}

	f.repo.prs[0].State = "MERGED"
	f.repo.cachedState = "OPEN"
	f.pass()
	f.pass()
	prReads, freshReads := f.repo.prReads, f.repo.freshReads
	f.pass()
	f.leases = f.newLeases()
	f.repo.cacheMissing = true
	f.pass()
	f.phase(Done)
	f.noGrant()
	if f.repo.prReads != prReads || f.repo.freshReads != freshReads {
		t.Fatalf("completed item made %d PR reads and %d fresh issue reads", f.repo.prReads-prReads, f.repo.freshReads-freshReads)
	}
	if f.repo.closes != 1 || f.repo.state != "CLOSED" {
		t.Fatalf("issue state %q after %d closes", f.repo.state, f.repo.closes)
	}

	f.repo.state = "OPEN"
	f.repo.cacheMissing = false
	f.pass()
	f.phase(Ready)
	if restarted := f.grant(implementer, 3); restarted.StartHead != defaultHead || f.repo.closes != 1 {
		t.Fatalf("reopened issue dispatched from %q after %d closes", restarted.StartHead, f.repo.closes)
	}
	f.leases = f.newLeases()
	f.pass()
	f.noGrant()
}

// A runner pushes the checkout head as Replaces for its first push. A delivery
// that starts from the default branch must compare the seeded work branch
// value instead, then use Replaces as usual for later rounds.
func TestWorkItemMovesDefaultBasedDelivery(t *testing.T) {
	for _, initial := range []string{"", "closed-head"} {
		name := "new branch"
		if initial != "" {
			name = "closed pull request"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			if initial == "" {
				if err := RecordPlan(t.Context(), f.store, issueNumber, 1, ""); err != nil {
					t.Fatal(err)
				}
			} else {
				f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: initial}}
				f.repo.branch = initial
			}
			f.pass()
			grant := f.grant(implementer, 1)
			if grant.StartHead != defaultHead {
				t.Fatalf("checkout head = %q, want %q", grant.StartHead, defaultHead)
			}
			replaces := grant.StartHead
			for i, commit := range []string{"first-passing", "second-passing"} {
				push := controlplane.PushReport{
					Generation: grant.Generation,
					Push: controlplane.Push{
						AttemptID: grant.ID, Number: int64(i + 1), Commit: commit, Replaces: replaces, Kind: controlplane.PushPassing,
					},
				}
				report := controlplane.SyncReport{Pushes: []controlplane.PushReport{push}}
				if _, err := f.leases.Sync(t.Context(), "worker", report); err != nil {
					t.Fatal(err)
				}
				f.pass()
				f.leases = f.newLeases()
				f.pass()
				answer, err := f.leases.Sync(t.Context(), "worker", report)
				if err != nil || len(answer.PushAcks) != 1 || !answer.PushAcks[0].Moved ||
					f.repo.branch != commit || f.repo.moves != i+1 {
					t.Fatalf("push %d: branch %q after %d moves, acknowledgements %+v, error %v",
						i+1, f.repo.branch, f.repo.moves, answer.PushAcks, err)
				}
				replaces = commit
			}
		})
	}
}

// A lost write response is recovered from GitHub's state before retrying.
func TestWorkItemRecoversLostCloseResponse(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.repo.prs = []github.PR{{Number: 42, State: "MERGED"}}
	f.repo.closeError = errors.New("lost response")
	if _, err := f.reconcile(ctx, f.key); !errors.Is(err, f.repo.closeError) {
		t.Fatalf("close error = %v", err)
	}
	f.leases = f.newLeases()
	f.pass()
	f.phase(Done)
	recorded, err := f.store.StepRecorded(ctx, f.key, closeStep(42))
	if err != nil || !recorded || f.repo.closes != 1 {
		t.Fatalf("checkpoint recorded = %v after %d closes, error %v", recorded, f.repo.closes, err)
	}
}

// A manual close with a PR still open must not hide a later merge. The
// checkpoint lets an issue reopened after that merge stay open.
func TestWorkItemObservesMergeAfterManualIssueClose(t *testing.T) {
	f := setup(t)
	f.repo.state = "CLOSED"
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN"}}
	f.pass()
	f.phase(Done)

	f.repo.prs[0].State = "MERGED"
	f.pass()
	f.repo.state = "OPEN"
	f.pass()
	f.phase(Ready)
	if f.repo.closes != 0 {
		t.Fatalf("reopened issue was closed %d times", f.repo.closes)
	}
}

func TestSyncReleasesWorkItemFromStoredPhase(t *testing.T) {
	f := setup(t)
	items := []string{f.key.ID}
	sync := func(runner string, want []string) {
		t.Helper()
		issueReads, prReads, freshReads := f.repo.issueReads, f.repo.prReads, f.repo.freshReads
		reply, err := f.leases.Sync(t.Context(), runner, controlplane.SyncReport{WorkItems: items})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(reply.Released, want) {
			t.Fatalf("runner %s released %q, want %q", runner, reply.Released, want)
		}
		if f.repo.issueReads != issueReads || f.repo.prReads != prReads || f.repo.freshReads != freshReads {
			t.Fatalf("sync for runner %s read GitHub", runner)
		}
	}

	f.repo.state = "CLOSED"
	sync("early", nil)
	f.pass()
	sync("late", items)
	f.repo.state = "OPEN"
	sync("late", items)
}

// A hold after posting demand must remove the old request before the runner
// asks for a lease.
func TestWorkItemWithdrawsDemandOnHold(t *testing.T) {
	f := setup(t)
	f.pass()
	f.phase(ToPlan)
	if _, err := f.store.Write(t.Context(), controlplane.Key{Kind: controlplane.Decision, ID: "hold/7/spend/cap"}, controlplane.Change{
		Phase: "held", Data: json.RawMessage(`{"request":{"Number":7,"Category":"spend","Cause":"cap"}}`), Cause: "held",
	}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(WaitMaintainer)
	f.noGrant()
}

// An expiry or an applied failure counts once against the job across phases
// and restarts. A late fenced result does not count the same expiry again.
func TestWorkItemRetriesFailureThenDispatchesDebugger(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "failed result"
		if expired {
			name = "expired lease"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			fail := func(grant controlplane.LeaseGrant) {
				report := controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation}
				if expired {
					f.now = f.now.Add(grant.TimeLeft + time.Second)
				} else {
					report.Result = &controlplane.AttemptResult{Outcome: measures.OutcomeFailed}
				}
				f.sync(report)
				f.leases = f.newLeases()
				if !expired {
					f.pass()
					f.noGrant()
				}
				f.pass()
			}
			f.pass()
			first := f.grant(planner, 1)
			fail(first)
			second := f.grant(planner, 2)
			if expired {
				f.sync(controlplane.AttemptReport{
					ID: first.ID, Generation: first.Generation,
					Result: &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
				})
			}
			fail(second)
			_, item := f.phase(ToPlan)
			if item.NextRole != debugger {
				t.Fatalf("next role = %q, want %q", item.NextRole, debugger)
			}
			f.grant(debugger, 3)
			f.leases = f.newLeases()
			f.pass()
			f.noGrant()
		})
	}
}

// A stale stored ready phase cannot authorise a merge once a live read says
// the issue is closed, even if the cached issue had been open.
func TestMergeReadinessReadsClosedIssue(t *testing.T) {
	f := setup(t)
	row, err := f.store.Get(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Write(t.Context(), f.key, controlplane.Change{
		ExpectedRevision: row.Revision, Phase: string(ReadyToMerge), Data: row.Data, Cause: "reviewed and checked",
	}); err != nil {
		t.Fatal(err)
	}
	f.repo.prs = []github.PR{{Number: 24, HeadOID: "head", State: "OPEN"}}
	f.repo.cachedState = "OPEN"
	f.repo.state = "CLOSED"
	pr, head, err := f.mergeReady(t.Context(), f.key)
	if err != nil || pr != 0 || head != "" || f.repo.freshReads == 0 {
		t.Fatalf("readiness for closed issue = %d %q, %v", pr, head, err)
	}
}

// Rejects approving a different head or ignoring a prerequisite of rule 15.
func TestReadyHeadUsesComputedFacts(t *testing.T) {
	f := Facts{
		PR: &PRFact{Number: 24, Head: "current"}, ChecksPassed: true, NitsSettled: true, ReviewRounds: 3,
		Reviews: []Review{{Generation: 1, Head: "current", Verdict: review.Approve}},
	}
	if pr, head := readyHead(f); pr != 24 || head != "current" {
		t.Fatalf("ready head = %d %q", pr, head)
	}
	for _, change := range []func(*Facts){
		func(f *Facts) { f.IssueClosed = true },
		func(f *Facts) { f.Hold = true },
		func(f *Facts) { f.NitsSettled = false },
		func(f *Facts) { f.ChecksPassed = false },
		func(f *Facts) { f.PR = &PRFact{Number: 24, Head: "other"} },
	} {
		snapshot := f
		change(&snapshot)
		if pr, head := readyHead(snapshot); pr != 0 || head != "" {
			t.Fatalf("head computed ready from %+v: %d %q", snapshot, pr, head)
		}
	}
}

// Rejects relying only on stored holds or on the cached issue, and applying a
// hold from a closed or merged PR. Checks and nits are supplied as facts.
func TestMergeReadinessHonorsActionNeededLabels(t *testing.T) {
	for _, test := range []struct {
		name       string
		issueLabel bool
		prLabel    bool
		prState    string
		want       Phase
	}{
		{name: "live issue", issueLabel: true, prState: "OPEN", want: WaitMaintainer},
		{name: "open PR", prLabel: true, prState: "OPEN", want: WaitMaintainer},
		{name: "closed PR", prLabel: true, prState: "CLOSED", want: Ready},
		{name: "merged PR", prLabel: true, prState: "MERGED", want: Done},
		{name: "no label", prState: "OPEN", want: ReadyToMerge},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setup(t)
			f.repo.cachedState = "OPEN"
			pr := github.PR{Number: 24, HeadOID: "head", State: test.prState}
			if test.issueLabel {
				f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
			}
			if test.prLabel {
				pr.Labels = []string{issues.ActionNeededLabel}
			}
			f.repo.prs = []github.PR{pr}
			if err := RecordReview(t.Context(), f.store, issueNumber, 1, pr.HeadOID, review.Approve); err != nil {
				t.Fatal(err)
			}
			facts, err := f.observe(t.Context(), f.key, itemRecord{Issue: issueNumber}, "", 3, true)
			if err != nil {
				t.Fatal(err)
			}
			facts.ChecksPassed, facts.NitsSettled = true, true
			phase, _ := Compute(facts)
			number, head := readyHead(facts)
			if phase != test.want || (number != 0 && head != "") != (test.want == ReadyToMerge) {
				t.Fatalf("phase %s, ready #%d at %q, want %s", phase, number, head, test.want)
			}
		})
	}
}

// Rejects considering only the most recent removal when A is restored
// after both A and B were removed from the queue.
func TestRestoredHeadStillShowsItsUnsettledRemoval(t *testing.T) {
	f := setup(t)
	f.repo.prs = []github.PR{{Number: 24, HeadOID: "A", State: "OPEN"}}
	record := MergeRecord{PR: 24, Head: "B", Removals: []MergeRemoval{
		{PR: 24, Head: "A", RemovalEvent: queue.RemovalEvent{ID: "removal-a"}},
		{PR: 24, Head: "B", RemovalEvent: queue.RemovalEvent{ID: "removal-b"}},
	}}
	if err := WriteMerge(t.Context(), f.store, f.key, controlplane.Resource{}, record, MergeRemoved, "", "queue removals"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(SettleRemoval)
	f.repo.prs[0].HeadOID = "C"
	f.pass()
	f.phase(WaitChecks)
}
