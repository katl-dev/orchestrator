package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	triageDraftTitle = "Persist the worker checkpoint"
	triageDraftBody  = "**Done when:** Restarting the worker preserves its checkpoint."
	triageTaskReason = "Recovery needs a durable checkpoint."
	triageTaskGuide  = "Read the new checkpoint before retrying recovery."
)

func filingTriageResult(action, body string, blockers []int) string {
	mode, guidance := "null", "null"
	if action == "task" {
		mode, guidance = `"plan"`, fmt.Sprintf("%q", triageTaskGuide)
	}
	var refs []string
	for _, n := range blockers {
		refs = append(refs, fmt.Sprint(n))
	}
	return fmt.Sprintf(`{"action":%q,"reason":%q,"guidance":%s,"mode":%s,"draft":{"title":%q,"body":%q,"workflow":null,"defect":"none","defect_pull_request":null,"blocked_by":[%s]}}`,
		action, triageTaskReason, guidance, mode, triageDraftTitle, body, strings.Join(refs, ","))
}

type triageFilingRepo struct {
	*triageGitHub
	client *github.Client
}

type interruptTriageFiling struct {
	draftFiler
	state filing.State
}

func (f interruptTriageFiling) File(ctx context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	result, next, err := f.draftFiler.File(ctx, batch)
	if err == nil && result.State == f.state {
		err = context.Canceled
	}
	return result, next, err
}

type triageFilingIssues struct {
	*github.Cache
	prs *triageGitHub
}

func (s triageFilingIssues) PR(ctx context.Context, number int) (github.PR, error) {
	return s.prs.PR(ctx, number)
}

func (s triageFilingIssues) RefreshPR(ctx context.Context, number int) (github.PR, error) {
	return s.prs.RefreshPR(ctx, number)
}

func (r triageFilingRepo) AddBlockedBy(ctx context.Context, source, blocker int) error {
	return r.client.AddBlockedBy(ctx, source, blocker)
}

type triageFilingFixture struct {
	triageFixture
	api    *githubtest.Server
	client *github.Client
}

func setupTriageFiling(t *testing.T, stop string) (triageFilingFixture, controlplane.LeaseGrant) {
	t.Helper()
	base, grant := existingTriageFixture(setup(t), stop)
	api, client := githubtest.New(t)
	f := triageFilingFixture{triageFixture: base, api: api, client: client}
	f.seed(issueNumber, "Recover a stopped worker", "The worker did not resume.")
	f.restart()
	return f, grant
}

func (f triageFilingFixture) seed(number int, title, body string) {
	f.api.Issues = append(f.api.Issues, githubtest.TestIssue{
		PostedIssue: githubtest.PostedIssue{Number: number, Title: title, Body: body},
		AuthorID:    1,
		State:       "OPEN",
	})
}

func (f triageFilingFixture) restart() {
	f.t.Helper()
	now := func() time.Time { return f.now }
	cache := github.NewCache(f.client, nil, nil)
	holds, err := decisions.New(f.store, decisions.NewAppGitHub(f.client, Branch), nil, decisions.Config{Prefix: "kindling", Now: now})
	if err != nil {
		f.t.Fatal(err)
	}
	filer, err := filing.New(f.store, f.client, cache, groomAdmitter{}, holds, filing.Config{Now: now})
	if err != nil {
		f.t.Fatal(err)
	}
	repo := triageFilingRepo{triageGitHub: f.gh, client: f.client}
	source := triageFilingIssues{Cache: cache, prs: f.gh}
	f.reconciler = newReconciler(f.store, f.newLeases(), f.budget, repo, source, fakeMaterial(true), holds)
	f.reconciler.now, f.filer = now, filer
}

func (f triageFilingFixture) setBlockerState(number int, state string) {
	f.t.Helper()
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	for i := range f.api.Issues {
		if f.api.Issues[i].Number == number {
			f.api.Issues[i].State = state
			return
		}
	}
	f.t.Fatalf("missing prerequisite #%d", number)
}

func (f triageFilingFixture) expectWrites(creates, links, blocker int) {
	f.t.Helper()
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	var want []github.IssueRef
	if blocker != 0 {
		want = []github.IssueRef{{Number: blocker, Repository: "o/r"}}
	}
	if len(f.api.Created) != creates || f.api.LinkAttempts != links || !slices.Equal(f.api.Blockers[issueNumber], want) {
		f.t.Fatalf("creates = %d, link attempts = %d, source blockers = %v, writes = %v",
			len(f.api.Created), f.api.LinkAttempts, f.api.Blockers[issueNumber], f.api.Writes)
	}
}

func (f triageFilingFixture) pass() {
	f.t.Helper()
	f.now = f.now.Add(time.Minute)
	f.fixture.pass()
}

func (f triageFilingFixture) interruptAfterLink() {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.t.Context())
	defer cancel()
	f.api.AfterWrite = func(write string) {
		if write == "link-7-100" {
			cancel()
		}
	}
	_, _, err := f.step(ctx, f.key)
	f.api.Mu.Lock()
	f.api.AfterWrite = nil
	f.api.Mu.Unlock()
	if !errors.Is(err, context.Canceled) {
		f.t.Fatalf("interrupted link returned %v", err)
	}
}

func (f triageFilingFixture) expectHold(category decisions.HoldCategory, reason string) {
	f.t.Helper()
	for range 8 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	holds, err := decisions.ListHolds(f.t.Context(), f.store)
	comments := f.api.Comments[issueNumber]
	if err != nil || len(holds) != 1 || !holds[0].Active() || holds[0].Category != category ||
		f.api.Labels[issueNumber] != issues.ActionNeededLabel || len(comments) != 1 ||
		!strings.Contains(comments[0].Body, reason) {
		f.t.Fatalf("holds = %+v (%v), label = %q, comments = %+v", holds, err, f.api.Labels[issueNumber], comments)
	}
}

// Reject duplicate creates or links across restarts, completing on a pending
// graph, and granting author work while the prerequisite is still open.
func TestWorkItemTriageFilingWaitsAndResumes(t *testing.T) {
	for _, action := range []string{"task", "design"} {
		for _, stop := range []string{"author with PR", "design review"} {
			t.Run(action+"/"+stop, func(t *testing.T) {
				f, triage := setupTriageFiling(t, stop)
				f.publishExistingWait(false)
				f.seed(unrelated, "Provide a storage volume", "Mount persistent disk space on the host.")
				f.reportTriage(triage, filingTriageResult(action, triageDraftBody, []int{unrelated}))
				f.filer = interruptTriageFiling{draftFiler: f.filer, state: filing.Filed}
				if _, _, err := f.step(t.Context(), f.key); !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupted filing returned %v", err)
				}
				f.expectWrites(1, 1, 0)
				if got := f.api.Blockers[100]; !slices.Equal(got, []github.IssueRef{{Number: unrelated, Repository: "o/r"}}) {
					t.Fatalf("draft blockers = %v", got)
				}
				f.restart()
				f.pass()
				f.expectWrites(1, 1, 0)
				f.interruptAfterLink()
				f.expectWrites(1, 2, 100)
				f.restart()
				f.pass()
				f.requireTriageCompletion(triage.Generation, false)
				f.store.AwaitDependencyGraph()
				f.pass()
				f.requireTriageCompletion(triage.Generation, false)
				f.noGrant()
				f.publishExistingWait(true)
				f.restart()
				f.pass()
				f.requireTriageCompletion(triage.Generation, true)
				f.pass()
				f.phase(WaitBlockers)
				f.noGrant()
				before, _, _ := f.readDecision()
				f.restart()
				f.pass()
				after, _, _ := f.readDecision()
				if before.Revision != after.Revision {
					t.Fatalf("completion replay changed the item: %d to %d", before.Revision, after.Revision)
				}
				f.setBlockerState(100, "CLOSED")
				f.publishExistingWait(false)
				f.pass()
				resumed := f.grant(implementer, triage.Generation+1)
				if action == "task" {
					for _, want := range []string{"## Triage guidance", triageTaskReason, triageTaskGuide} {
						if !strings.Contains(resumed.Brief, want) {
							t.Errorf("author brief missing %q", want)
						}
					}
				} else if strings.Contains(resumed.Brief, "## Triage guidance") {
					t.Error("design decision gave the author triage guidance")
				}
				f.pass()
				f.noGrant()
				f.requireAttempts(int(triage.Generation + 1))
				f.expectWrites(1, 2, 100)
			})
		}
	}
}

// Reject creating an issue when intake already found an identical open draft.
func TestWorkItemTriageFilingMatchesOpenIssue(t *testing.T) {
	f, triage := setupTriageFiling(t, "author")
	f.seed(successor, triageDraftTitle, triageDraftBody)
	f.reportTriage(triage, filingTriageResult("task", triageDraftBody, nil))
	f.pass()
	f.pass()
	f.expectWrites(0, 1, successor)
	f.requireTriageCompletion(triage.Generation, false)
	f.publishExistingWait(true)
	f.pass()
	f.requireTriageCompletion(triage.Generation, true)
	f.noGrant()
}

// Reject staging a closed standing issue, adding an edge after closure, or
// abandoning a verified (or already written) edge after its blocker closes.
func TestWorkItemTriageFilingBlockerClosure(t *testing.T) {
	for _, when := range []string{"before staging", "before add", "after add", "after verification"} {
		t.Run(when, func(t *testing.T) {
			f, triage := setupTriageFiling(t, "author")
			f.publishExistingWait(false)
			f.reportTriage(triage, filingTriageResult("design", triageDraftBody, nil))
			if when == "before staging" {
				f.filer = interruptTriageFiling{draftFiler: f.filer, state: filing.Filed}
				if _, _, err := f.step(t.Context(), f.key); !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupted filing returned %v", err)
				}
				f.restart()
			} else {
				f.pass()
			}
			switch when {
			case "after add":
				f.interruptAfterLink()
				f.restart()
			case "after verification":
				f.pass()
				f.requireTriageCompletion(triage.Generation, false)
				delete(f.api.Blockers, issueNumber)
			}
			f.setBlockerState(100, "CLOSED")
			f.pass()
			if when == "before staging" || when == "before add" {
				f.expectHold(decisions.HoldStop, "Prerequisite #100 is no longer open.")
				f.expectWrites(1, 0, 0)
				f.requireTriageCompletion(triage.Generation, false)
				if when == "before staging" {
					f.setBlockerState(100, "OPEN")
					delete(f.api.Labels, issueNumber)
					f.publishExistingWait(true)
					f.pass()
					f.pass()
					f.expectWrites(1, 1, 100)
					f.requireTriageCompletion(triage.Generation, true)
				}
				return
			}
			if when == "after verification" {
				f.expectWrites(1, 1, 0)
			} else {
				f.expectWrites(1, 1, 100)
			}
			f.requireTriageCompletion(triage.Generation, true)
			f.pass()
			f.grant(implementer, triage.Generation+1)
		})
	}
}

// Reject sending an add when the blocker was open at staging and preflight
// but closed by the time the write intent was saved.
func TestWorkItemTriageFilingClosesAtLinkIntent(t *testing.T) {
	f, triage := setupTriageFiling(t, "author")
	f.reportTriage(triage, filingTriageResult("task", triageDraftBody, nil))
	f.pass()
	_, _, d := f.readDecision()
	target := func(context.Context) (github.PR, string, error) {
		return github.PR{}, "", nil
	}
	save := func(_ context.Context, step string) error {
		if strings.HasSuffix(step, "-intent") {
			f.setBlockerState(100, "CLOSED")
		}
		return nil
	}
	err := f.transferTriageWait(t.Context(), &d.Progress.Transfers[0], true, target, save)
	want := triageRefusal("Prerequisite #100 is no longer open.")
	if !errors.Is(err, want) {
		t.Fatalf("transfer returned %v, want %v", err, want)
	}
	f.expectWrites(1, 0, 0)
}

// Reject advancing a new draft while an unrelated filing batch holds the source.
func TestWorkItemTriageFilingRespectsScopedHold(t *testing.T) {
	f, triage := setupTriageFiling(t, "author")
	f.reportTriage(triage, filingTriageResult("task", triageDraftBody, nil))
	req := decisions.HoldRequest{
		Number:   issueNumber,
		Category: decisions.HoldFiling,
		Cause:    "7-followups-1",
		What:     "The follow-up filing needs attention.",
	}
	for range 3 {
		_, next, err := f.decisions.Hold(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(next)
	}
	f.expectHold(decisions.HoldFiling, "The follow-up filing needs attention.")
	f.expectWrites(0, 0, 0)
	f.requireTriageCompletion(triage.Generation, false)
}

// Reject both filing without guidance in a stored task and treating a filing
// refusal as an additional triage stop hold after release.
func TestWorkItemTriageFilingRefusals(t *testing.T) {
	t.Run("blank guidance", func(t *testing.T) {
		f, triage := setupTriageFiling(t, "author")
		f.reportTriage(triage, filingTriageResult("task", triageDraftBody, nil))
		row, item, d := f.readDecision()
		d.Result = []byte(strings.Replace(string(d.Result), triageTaskGuide, "  ", 1))
		if err := f.saveItemProgress(t.Context(), f.key, &row, item); err != nil {
			t.Fatal(err)
		}
		f.expectHold(decisions.HoldStop, "A prerequisite task requires guidance for the next attempt.")
		f.expectWrites(0, 0, 0)
	})
	t.Run("intake refuses again after release", func(t *testing.T) {
		f, triage := setupTriageFiling(t, "author with PR")
		f.reportTriage(triage, filingTriageResult("task", triageDraftBody, nil))
		config := strings.Replace(fixtureTarget, `required_section = "Done when"`, `required_section = "Acceptance"`, 1)
		if err := f.store.RecordTarget([]byte(config), "updated-intake"); err != nil {
			t.Fatal(err)
		}
		f.expectHold(decisions.HoldFiling, "Acceptance")
		f.restart()
		delete(f.api.Labels, issueNumber)
		f.filer = interruptTriageFiling{draftFiler: f.filer, state: filing.Refused}
		if _, _, err := f.step(t.Context(), f.key); !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted filing refusal returned %v", err)
		}
		f.restart()
		f.pass()
		_, _, d := f.readDecision()
		holds, err := decisions.ListHolds(t.Context(), f.store)
		if !d.Progress.Superseded || d.Progress.Refusal == "" || len(holds) != 1 ||
			holds[0].Active() || len(f.api.Comments[issueNumber]) != 1 || err != nil {
			t.Fatalf("progress = %+v, holds = %+v (%v), comments = %+v",
				d.Progress, holds, err, f.api.Comments[issueNumber])
		}
		f.requireTriageCompletion(triage.Generation, false)
		f.expectWrites(0, 0, 0)
		f.pass()
		resumed := f.grant(implementer, triage.Generation+1)
		if strings.Contains(resumed.Brief, "## Triage guidance") {
			t.Error("superseded task gave the author triage guidance")
		}
	})
}

// Reject stranding a filing that succeeds when its hold is released.
func TestWorkItemTriageFilingSucceedsAfterRelease(t *testing.T) {
	f, triage := setupTriageFiling(t, "author")
	f.reportTriage(triage, filingTriageResult("design", triageDraftBody, nil))
	config := strings.Replace(fixtureTarget, `required_section = "Done when"`, `required_section = "Acceptance"`, 1)
	if err := f.store.RecordTarget([]byte(config), "updated-intake"); err != nil {
		t.Fatal(err)
	}
	f.expectHold(decisions.HoldFiling, "Acceptance")
	if err := f.store.RecordTarget([]byte(fixtureTarget), "restored-intake"); err != nil {
		t.Fatal(err)
	}
	delete(f.api.Labels, issueNumber)
	f.pass()
	f.expectWrites(1, 0, 0)
	f.pass()
	f.expectWrites(1, 0, 0)
	f.pass()
	f.expectWrites(1, 1, 100)
	f.publishExistingWait(true)
	f.pass()
	f.requireTriageCompletion(triage.Generation, true)
	f.noGrant()
}
