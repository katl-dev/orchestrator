package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

type reviewFake struct {
	*fakeRepository
	checks         []github.Check
	outputs        []github.ReviewOutput
	compareFailure string
	comparisons    [][2]string
	refuseCheck    bool
	checkCreates   int
	renderError    error
}

func (g *reviewFake) KeepCheck(ctx context.Context, now time.Time, intent *github.KeyedCreate, check github.Check, save func(context.Context) error) (github.Progress, error) {
	if g.refuseCheck {
		return intent.Step(ctx, now, "check", check.Key, github.Scope{
			Create: func(context.Context) (int64, error) {
				g.checkCreates++
				return 0, &github.StatusError{Status: http.StatusUnprocessableEntity}
			},
			Save: save,
		})
	}
	g.checks = append(g.checks, check)
	return github.Progress{Done: true}, nil
}

func (g *reviewFake) KeepReview(ctx context.Context, _ time.Time, _ string, _ int, _ string, output github.ReviewOutput, record *github.ReviewRecord, scope github.Scope) (github.Progress, error) {
	g.outputs = append(g.outputs, output)
	if g.renderError != nil {
		return github.Progress{}, g.renderError
	}
	record.Create.ObjectID = int64(len(g.outputs))
	record.Submitted = true
	return github.Progress{Done: true}, scope.Save(ctx)
}

func (*reviewFake) ReviewHTMLURL(int, int64) string { return "https://example.test/review" }

func (g *reviewFake) ComparePatches(ctx context.Context, from, to string) ([]byte, error) {
	g.comparisons = append(g.comparisons, [2]string{from, to})
	if g.compareFailure != "" && g.compareFailure == from {
		return nil, &github.StatusError{Status: http.StatusNotFound}
	}
	return nil, nil
}

type reviewFixture struct {
	*fixture
	r  reviewController
	gh *reviewFake
}

func setupReview(t *testing.T, config ...string) *reviewFixture {
	t.Helper()
	agents := fixtureAgents(false)
	agents.Families = map[string]string{"plan-model": "first", "write-model": "first", "fallback-model": "second", "debug-model": "author"}
	for _, role := range []string{reviewer, riskyReviewer, checker, rechecker} {
		agents.Roles[role] = agents.Roles[planner]
	}
	f := setupWithAgents(t, agents, config...)
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", BaseRef: "main", BaseOID: defaultHead, HeadOID: "head", Author: github.Actor{ID: botAccount}}}
	gh := &reviewFake{fakeRepository: f.repo}
	r := reviewController{reconciler: newReconciler(f.store, f.leases, f.budget, gh, f.repo, f.material, nil), reviewRepo: gh, settle: f.store.SettleApplied}
	return &reviewFixture{fixture: f, r: r, gh: gh}
}

func (f *reviewFixture) reviewPass() {
	f.t.Helper()
	if _, err := f.r.reconcileReview(f.t.Context(), f.key); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reviewFixture) end(g controlplane.LeaseGrant, body string) {
	f.t.Helper()
	f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: harnessResult(f.t, body)})
}

func (f *reviewFixture) facts() Facts {
	f.t.Helper()
	cfg, _, _ := f.store.Target()
	row, err := f.store.Get(f.t.Context(), f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		f.t.Fatal(err)
	}
	facts, err := f.observe(f.t.Context(), f.key, item, cfg, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return facts
}

const (
	noFindings      = `{"summary":"Approved.","findings":[],"open_decision":null}`
	foundDefect     = `{"summary":"Found an error.","findings":[{"question":"defect","at":{"path":"main.go","line":2},"origin":"change","trigger":"ordinary","consequence":"wrong_result","effect":"The input fails.","on_main":"The input succeeds.","elsewhere":[],"evidence":"The changed parser rejects empty input.","edit":null,"title":"Handle empty input","done_when":"Empty input succeeds.","carries":null}],"open_decision":null}`
	confirmedDefect = `{"checks":[{"finding":"1","holds":"yes","reason":"The parser rejects empty input.","origin":"change","trigger":"ordinary","consequence":"wrong_result","confirmed":[],"duplicate":null,"group":null}]}`
	refutedDefect   = `{"checks":[{"finding":"1","holds":"no","reason":"The caller accepts empty input.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}]}`
)

// Rejects conjunction of marks, issue-only labels and truncated diffs with no paths configured.
func TestReviewRiskMarks(t *testing.T) {
	for _, test := range []struct {
		name, cfg              string
		path                   github.ChangedPaths
		issue, pr, plan, risky bool
	}{
		{name: "path", cfg: "[risk]\npaths = [\"boot/**\"]", path: github.ChangedPaths{Paths: []string{"boot/kernel"}}, risky: true},
		{name: "issue", cfg: "[risk]\nlabel = \"risk/changed\"", issue: true, risky: true},
		{name: "pull request", cfg: "[risk]\nlabel = \"risk/changed\"", pr: true, risky: true},
		{name: "plan", plan: true, risky: true},
		{name: "ordinary", path: github.ChangedPaths{Truncated: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setupReview(t, test.cfg)
			f.repo.changedPaths = test.path
			if test.issue {
				f.repo.liveLabels = map[string]github.Attribution{"risk/changed": {}}
			}
			if test.pr {
				f.repo.prs[0].Labels = []string{"risk/changed"}
			}
			if test.plan {
				if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 1, Risk: []PlanRisk{{Category: "security"}}}); err != nil {
					t.Fatal(err)
				}
			}
			f.reviewPass()
			if facts := f.facts(); facts.Unclassified || facts.Risky != test.risky {
				t.Fatalf("classification = %+v", facts)
			}
			role := reviewer
			if test.risky {
				role = riskyReviewer
			}
			f.grant(role, 1)
		})
	}
}

// Rejects keeping approval after a risk label or withdrawing review-owned demand
// in the WorkItem controller.
func TestReviewClassChangeAndDemandOwnership(t *testing.T) {
	f := setupReview(t, "[risk]\nlabel = \"risk/changed\"")
	f.reviewPass()
	f.pass()
	g := f.grant(reviewer, 1)
	f.end(g, noFindings)
	f.pass()
	a, err := f.store.Attempt(t.Context(), g.ID)
	if err != nil || a.State != measures.StateEnded {
		t.Fatalf("review was settled by WorkItem: %+v (%v)", a, err)
	}
	f.reviewPass()
	f.reviewPass()
	if f.facts().verdict() != review.Approve {
		t.Fatal("approval missing")
	}
	f.repo.prs[0].Labels = []string{"risk/changed"}
	if f.facts().verdict() != "" {
		t.Fatal("ordinary approval covers risky head")
	}
	n, _, err := f.mergeReady(t.Context(), f.key)
	if err != nil || n != 0 {
		t.Fatalf("risky head merge-ready: %d (%v)", n, err)
	}
	f.reviewPass()
	f.pass()
	f.grant(riskyReviewer, 2)
}

// Rejects settlement before posting, duplicate posts across a restart, and
// accepting the finder's allegation without the checker's verified facts.
func TestReviewCheckerSettlement(t *testing.T) {
	for _, test := range []struct {
		name, checked string
		verdict       review.Verdict
	}{
		{"confirmed", confirmedDefect, review.Changes},
		{"refuted", refutedDefect, review.Approve},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setupReview(t)
			f.reviewPass()
			g := f.grant(reviewer, 1)
			f.end(g, foundDefect)
			f.reviewPass()
			f.reviewPass()
			check := f.grant(checker, 2)
			c := check.ResultContext
			template, err := roles.Load(checker)
			if err != nil || c == nil || len(c.Elsewhere) != 1 {
				t.Fatalf("checker context = %+v (%v)", c, err)
			}
			if err := template.Validate([]byte(test.checked), roles.Context{Elsewhere: c.Elsewhere}); err != nil {
				t.Fatal(err)
			}
			f.end(check, test.checked)
			f.pass()
			a, err := f.store.Attempt(t.Context(), check.ID)
			if err != nil || a.State != measures.StateEnded {
				t.Fatalf("premature checker settlement: %+v (%v)", a, err)
			}
			// The durable verdict is committed before settlement. Simulate a
			// restart at precisely that boundary.
			f.r.settle = func(context.Context, string) (bool, error) { return false, errors.New("interrupted settlement") }
			if _, err := f.r.reconcileReview(t.Context(), f.key); err == nil {
				t.Fatal("expected interrupted settlement")
			}
			f.r = reviewController{
				reconciler: newReconciler(f.store, f.leases, f.budget, f.gh, f.repo, f.material, nil),
				reviewRepo: f.gh, settle: f.store.SettleApplied,
			}
			f.reviewPass()
			f.reviewPass()
			if len(f.gh.outputs) != 1 || f.gh.outputs[0].Verdict != test.verdict {
				t.Fatalf("posts = %+v", f.gh.outputs)
			}
			if test.verdict == review.Approve {
				dropped := f.gh.outputs[0].Dropped
				if len(dropped) != 1 || dropped[0].Reason.Markdown() != "The caller accepts empty input." {
					t.Fatalf("refutation = %+v", dropped)
				}
			}
			checkState := f.gh.checks[len(f.gh.checks)-1]
			if checkState.Status != "completed" || !strings.Contains(checkState.Title, string(test.verdict)) {
				t.Fatalf("review check = %+v", checkState)
			}
			if f.facts().verdict() != test.verdict {
				t.Fatal("wrong stored verdict")
			}
			if test.verdict == review.Changes {
				f.pass()
				f.phase(ToFix)
			}
			// An author's new head always receives a full review. Its brief and
			// lease allow a finding to carry a verified earlier finding.
			if test.verdict == review.Changes {
				f.repo.prs[0].HeadOID = "new"
				f.pass()
				f.reviewPass()
				g := f.grant(reviewer, 3)
				c := g.ResultContext
				if c == nil || !c.LaterRound || c.EarlierFindings != 1 {
					t.Fatalf("later context = %+v", c)
				}
				body := strings.Replace(foundDefect, `"carries":null`, `"carries":"1"`, 1)
				template, err := roles.Load(reviewer)
				if err != nil {
					t.Fatal(err)
				}
				if err := template.Validate([]byte(body), roles.Context{LaterRound: c.LaterRound, EarlierFindings: c.EarlierFindings}); err != nil {
					t.Fatal(err)
				}
				f.end(g, body)
				f.reviewPass()
				f.reviewPass()
				g = f.grant(checker, 4)
				f.end(g, confirmedDefect)
				f.reviewPass()
				if len(f.gh.outputs) != 2 || f.gh.outputs[1].Verdict != review.Changes {
					t.Fatalf("carried blocking finding was capped: %+v", f.gh.outputs)
				}
			}
		})
	}
}

type reviewFiler struct {
	batches []filing.Batch
}

func (f *reviewFiler) File(_ context.Context, b filing.Batch) (filing.Result, time.Duration, error) {
	f.batches = append(f.batches, b)
	return filing.Result{State: filing.Filed}, 0, nil
}

// Rejects filing before merge, repeat filing, and reviewing a foreign PR.
func TestReviewFollowupAndForeignPR(t *testing.T) {
	f := setupReview(t)
	f.repo.prs[0].Author.ID = 999
	f.reviewPass()
	f.noGrant()
	if len(f.gh.checks) != 0 || len(f.gh.outputs) != 0 {
		t.Fatal("foreign PR received review output")
	}
	f.repo.prs[0].Author.ID = botAccount
	filer := &reviewFiler{}
	f.r.filer = filer
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.end(g, foundDefect)
	f.reviewPass()
	f.reviewPass()
	c := f.grant(checker, 2)
	f.end(c, strings.Replace(confirmedDefect, `"trigger":"ordinary"`, `"trigger":"operator"`, 1))
	f.reviewPass()
	if len(filer.batches) != 0 {
		t.Fatal("filed before merge")
	}
	f.repo.prs[0].HeadOID = "last"
	f.reviewPass()
	g = f.grant(reviewer, 3)
	f.end(g, strings.Replace(foundDefect, "Handle empty input", "Last finding", 1))
	f.reviewPass()
	f.reviewPass()
	c = f.grant(checker, 4)
	f.end(c, strings.Replace(confirmedDefect, `"trigger":"ordinary"`, `"trigger":"operator"`, 1))
	f.reviewPass()
	f.repo.prs[0].State = "MERGED"
	f.repo.state = "CLOSED"
	if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 5}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.reviewPass()
	}
	if len(filer.batches) != 1 {
		t.Fatalf("filing batches = %+v", filer.batches)
	}
	b := filer.batches[0]
	if b.Source != 42 || b.Home != issueNumber || len(b.Drafts) != 1 || !b.Drafts[0].Defect || b.Drafts[0].Title.Markdown() != "Last finding" || !strings.Contains(b.Drafts[0].Body.Markdown(), "Empty input succeeds.") {
		t.Fatalf("draft = %+v", b)
	}
}

// moveReviewHead records delivery through the same push and settlement
// operations as a runner and then exposes the new head from GitHub.
func (f *reviewFixture) moveReviewHead(role, head string) {
	f.t.Helper()
	ctx := f.t.Context()
	old := f.repo.prs[0].HeadOID
	moving := controlplane.Grant{
		WorkItem: f.key.ID, Role: role, WritesBranch: true,
		Branch: Branch(issueNumber), StartHead: old,
	}
	switch role {
	case controlplane.RebaseRole:
		moving.Inputs = controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: defaultHead}}
	case debugger:
		moving.Profile = "fixture/debug/high"
	default:
		moving.Profile = "fixture/write/medium"
	}
	a, err := f.store.GrantAttempt(ctx, moving)
	if err != nil {
		f.t.Fatal(err)
	}
	push := controlplane.Push{AttemptID: a.ID, Number: 1, Commit: head, Replaces: old, Kind: controlplane.PushPassing, Environment: "shell"}
	if _, move, err := f.store.RecordPush(ctx, push); err != nil || !move {
		f.t.Fatalf("push = %t (%v)", move, err)
	}
	if err := f.store.RecordPushOutcome(ctx, a.ID, 1, controlplane.PushMoved); err != nil {
		f.t.Fatal(err)
	}
	if _, _, err := f.store.EndAttempt(ctx, a.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.SettleApplied(ctx, a.ID); err != nil {
		f.t.Fatal(err)
	}
	f.repo.prs[0].HeadOID = head
}

// Rejects carrying approval across a new author delivery, or after a stale
// comparison, and settling the Re-checker before it owns the carried verdict.
func TestReviewRecheckMovedHeads(t *testing.T) {
	for _, test := range []struct {
		name, role, verdict string
		risky               bool
	}{
		{name: "holds", role: controlplane.RebaseRole, verdict: "holds"},
		{name: "stale", role: controlplane.RebaseRole, verdict: "stale"},
		{name: "author delivery", role: implementer},
		{name: "new risk mark", role: controlplane.RebaseRole, risky: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setupReview(t, "[risk]\nlabel = \"risk/changed\"")
			ctx := t.Context()
			f.reviewPass()
			g := f.grant(reviewer, 1)
			f.end(g, noFindings)
			f.reviewPass()
			f.reviewPass()
			f.moveReviewHead(test.role, "new")

			if test.risky {
				f.repo.prs[0].Labels = []string{"risk/changed"}
			}
			f.reviewPass()
			if test.risky {
				f.grant(riskyReviewer, 3)
				return
			}
			if test.role == implementer {
				g := f.grant(reviewer, 3)
				if g.Profile != "alternate/plan/low" {
					t.Fatalf("reviewer followed the author's family: %s", g.Profile)
				}
				f.end(g, foundDefect)
				f.reviewPass()
				f.reviewPass()
				g = f.grant(checker, 4)
				if g.Profile != "alternate/plan/low" {
					t.Fatalf("checker followed the author's family: %s", g.Profile)
				}
				return
			}
			g = f.grant(rechecker, 3)
			if g.ReviewedHead != "head" || g.StartHead != "new" {
				t.Fatalf("comparison = %+v", g)
			}
			f.end(g, `{"verdict":"`+test.verdict+`","reason":"The change was compared."}`)
			f.pass()
			a, err := f.store.Attempt(ctx, g.ID)
			if err != nil || a.State != measures.StateEnded {
				t.Fatalf("premature rechecker settlement: %+v (%v)", a, err)
			}
			if test.verdict == "holds" {
				f.r.settle = func(context.Context, string) (bool, error) {
					check := f.gh.checks[len(f.gh.checks)-1]
					if check.Conclusion != "success" {
						t.Fatal("settled the re-check before keeping its approval check")
					}
					return false, errors.New("interrupted settlement")
				}
				if _, err := f.r.reconcileReview(ctx, f.key); err == nil {
					t.Fatal("expected interrupted settlement")
				}
				f.r.settle = f.store.SettleApplied
			}
			f.reviewPass()
			f.reviewPass()
			if test.verdict == "holds" {
				if f.facts().verdict() != review.Approve || len(f.gh.outputs) != 1 {
					t.Fatal("approval was not carried")
				}
				check := f.gh.checks[len(f.gh.checks)-1]
				if check.Conclusion != "success" || !strings.Contains(check.Summary, "https://example.test/review") {
					t.Fatalf("carried review check = %+v", check)
				}
				f.noGrant()
				return
			}
			f.grant(reviewer, 4)
		})
	}
}

// Rejects filing a widespread defect as a block, or naming a site that the
// checker did not confirm in the follow-up draft.
func TestReviewArchitectureFollowupUsesConfirmedSites(t *testing.T) {
	f := setupReview(t)
	filer := &reviewFiler{}
	f.r.filer = filer
	f.reviewPass()
	g := f.grant(reviewer, 1)
	finding := strings.Replace(foundDefect, `"elsewhere":[]`, `"elsewhere":[{"path":"confirmed.go","line":2},{"path":"refuted.go","line":3}]`, 1)
	f.end(g, finding)
	f.reviewPass()
	f.reviewPass()
	g = f.grant(checker, 2)
	if c := g.ResultContext; c == nil || len(c.Elsewhere) != 1 || len(c.Elsewhere[0]) != 2 {
		t.Fatalf("checker did not receive listed sites: %+v", c)
	}
	f.end(g, strings.Replace(confirmedDefect, `"confirmed":[]`, `"confirmed":[{"path":"confirmed.go","line":2}]`, 1))
	f.reviewPass()
	if f.facts().verdict() != review.Approve || f.gh.outputs[0].Findings[0].Disposition != review.ArchitectureFollowUp {
		t.Fatal("a confirmed wider defect did not become an architecture follow-up")
	}
	f.repo.prs[0].State = "MERGED"
	f.reviewPass()
	if len(filer.batches) != 1 || len(filer.batches[0].Drafts) != 1 {
		t.Fatalf("drafts = %+v", filer.batches)
	}
	body := filer.batches[0].Drafts[0].Body.Markdown()
	if !strings.Contains(body, "confirmed.go") || strings.Contains(body, "refuted.go") {
		t.Fatalf("draft contains wrong sites: %s", body)
	}
}

// Rejects treating a new blocker on an unchanged line as an additional block
// in a later round. The fake comparison has no newly added lines.
func TestReviewLaterRoundCapsNewBlock(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.end(g, foundDefect)
	f.reviewPass()
	f.reviewPass()
	g = f.grant(checker, 2)
	f.end(g, confirmedDefect)
	f.reviewPass()
	f.repo.prs[0].HeadOID = "new"
	f.reviewPass()
	g = f.grant(reviewer, 3)
	f.end(g, foundDefect)
	f.reviewPass()
	f.reviewPass()
	g = f.grant(checker, 4)
	f.end(g, confirmedDefect)
	f.reviewPass()
	if len(f.gh.outputs) != 2 || f.facts().verdict() != review.Approve {
		t.Fatalf("later review = %+v", f.gh.outputs)
	}
	finding := f.gh.outputs[1].Findings[0]
	if finding.Disposition != review.FollowUp || !finding.Capped {
		t.Fatalf("new finding on an existing line was not capped: %+v", finding)
	}
}

// Rejects selecting an older approval by risk class when a newer round
// rejected the same head.
func TestReviewClassChangeCannotReviveApproval(t *testing.T) {
	f := setupReview(t, "[risk]\nlabel = \"risk/changed\"")
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.end(g, noFindings)
	f.reviewPass()
	f.repo.prs[0].Labels = []string{"risk/changed"}
	f.reviewPass()
	g = f.grant(riskyReviewer, 2)
	f.end(g, foundDefect)
	f.reviewPass()
	f.reviewPass()
	g = f.grant(checker, 3)
	f.end(g, confirmedDefect)
	f.reviewPass()
	if f.facts().verdict() != review.Changes {
		t.Fatal("risky rejection missing")
	}
	f.repo.prs[0].Labels = nil
	facts := f.facts()
	if facts.verdict() != "" || reviewInForce(facts, facts.PR.Head) != nil {
		t.Fatal("obsolete ordinary approval revived")
	}
	f.reviewPass()
	f.grant(reviewer, 4)
}

// Rejects discarding an ended result when the branch listing is incomplete,
// including when another PR survives that listing.
func TestReviewRecoversOmittedPR(t *testing.T) {
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprint(other), func(t *testing.T) {
			f := setupReview(t)
			f.reviewPass()
			g := f.grant(reviewer, 1)
			f.end(g, noFindings)
			f.repo.hideBranchPRNumber = 42
			if other {
				f.repo.prs = append(f.repo.prs, github.PR{Number: 43, State: "OPEN", Author: github.Actor{ID: botAccount}, HeadOID: "other"})
			}
			f.reviewPass()
			a, err := f.store.Attempt(t.Context(), g.ID)
			if err != nil || a.State != measures.StateSettled || len(f.gh.outputs) != 1 {
				t.Fatalf("omitted review not applied: %+v, posts %d, err %v", a, len(f.gh.outputs), err)
			}
			rounds, err := itemReviews(t.Context(), f.store, f.key)
			if err != nil || len(rounds) != 1 || rounds[0].PR != 42 || rounds[0].Verdict != review.Approve {
				t.Fatalf("rounds = %+v (%v)", rounds, err)
			}
			lastCheck := f.gh.checks[len(f.gh.checks)-1]
			if lastCheck.Status != "completed" || lastCheck.Conclusion != "success" {
				t.Fatalf("omitted head's review check = %+v", lastCheck)
			}
			f.repo.hideBranchPRNumber = 0
			f.reviewPass()
			if len(f.gh.outputs) != 1 {
				t.Fatal("second review after complete listing")
			}
		})
	}
}

// Rejects bypassing backoff through a checkpoint's own requeue.
func TestReviewCheckRefusalWaits(t *testing.T) {
	f := setupReview(t)
	f.gh.refuseCheck = true
	f.r.now = func() time.Time { return f.now }
	if _, err := f.r.reconcileReview(t.Context(), f.key); err == nil {
		t.Fatal("expected check refusal")
	}
	for range 3 {
		delay, err := f.r.reconcileReview(t.Context(), f.key)
		if err != nil || delay <= 0 {
			t.Fatalf("retry delay = %s (%v)", delay, err)
		}
	}
	if f.gh.checkCreates != 1 {
		t.Fatalf("refused creates = %d", f.gh.checkCreates)
	}
	f.now = f.now.Add(interval)
	if _, err := f.r.reconcileReview(t.Context(), f.key); err == nil || f.gh.checkCreates != 2 {
		t.Fatalf("due retry failed: %d (%v)", f.gh.checkCreates, err)
	}
}

// Rejects stalling a later round when the old comparison no longer exists,
// or capping an unverified new block using an unreadable diff.
func TestReviewUnavailableEarlierComparison(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.end(g, foundDefect)
	f.reviewPass()
	f.reviewPass()
	g = f.grant(checker, 2)
	f.end(g, confirmedDefect)
	f.reviewPass()
	f.repo.prs[0].HeadOID = "new"
	f.gh.compareFailure = "head"
	f.reviewPass()
	g = f.grant(reviewer, 3)
	if !strings.Contains(g.Brief, "comparison with the earlier head is unavailable") || g.Files["earlier.patch"] != nil {
		t.Fatalf("wrong unavailable-comparison brief: %s", g.Brief)
	}
	f.end(g, foundDefect)
	f.reviewPass()
	f.reviewPass()
	g = f.grant(checker, 4)
	f.end(g, confirmedDefect)
	f.reviewPass()
	if len(f.gh.outputs) != 2 || f.facts().verdict() != review.Changes {
		t.Fatalf("unreadable diff capped the finding: %+v", f.gh.outputs)
	}
}

// Rejects rendering model-facing locations or edit literals as GitHub Markdown.
func TestReviewBriefPreservesLiteralFindingData(t *testing.T) {
	var parsed reviewerResult
	if err := json.Unmarshal([]byte(foundDefect), &parsed); err != nil {
		t.Fatal(err)
	}
	finding := parsed.Findings[0]
	finding.At.Path = "src/@app/parser.go"
	finding.Elsewhere = []resultSite{{Path: "src/@app/other.go", Line: 2}}
	edit := `[{"at":{"path":"src/@app/parser.go","line":2},"text":"@app old <!--","replace":["@app new <!--"]}]`
	if err := json.Unmarshal([]byte(edit), &finding.Edit); err != nil {
		t.Fatal(err)
	}
	parsed.Findings[0] = finding
	brief := reviewFindingsBrief(Review{}, reviewerResult{}, parsed)
	_, serialized, ok := strings.Cut(brief, "Finding 1: ")
	if !ok {
		t.Fatalf("missing numbered finding: %q", brief)
	}
	var decoded findingResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(serialized)), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.At != finding.At || decoded.Elsewhere[0] != finding.Elsewhere[0] ||
		*decoded.Edit[0].Text != *finding.Edit[0].Text || decoded.Edit[0].Replace[0] != finding.Edit[0].Replace[0] {
		t.Fatalf("literal finding changed in brief: %s", brief)
	}
}

// Rejects the WorkItem controller leasing a runner gate on an otherwise
// admitted foreign PR, even while the Review controller leaves it alone.
func TestReviewForeignPRAlsoGetsNoRunnerGate(t *testing.T) {
	f := setupReview(t, "[gates.vm]\ncommand = [\"vm\"]\ntimeout = \"1h\"\npaths = [\"boot/**\"]")
	f.repo.prs[0].Author.ID = botAccount + 1
	f.repo.changedPaths = github.ChangedPaths{Paths: []string{"boot/kernel"}}
	f.reviewPass()
	f.pass()
	answer := f.syncReport(controlplane.SyncReport{Labels: []string{"fixture", "alternate"}, FreeSlots: map[string]int{"agent": 1, "build": 1, "vm": 1}, SupportsGateBase: true})
	if len(answer.Granted) != 0 || len(f.gh.checks) != 0 || len(f.gh.outputs) != 0 {
		t.Fatalf("foreign head received work: %+v", answer.Granted)
	}
	keys, err := f.store.ActiveGateChecks(t.Context(), f.key)
	if err != nil || len(keys) != 0 {
		t.Fatalf("foreign head gate checks: %v (%v)", keys, err)
	}
}

func TestReviewFollowupSection(t *testing.T) {
	var parsed reviewerResult
	if err := json.Unmarshal([]byte(foundDefect), &parsed); err != nil {
		t.Fatal(err)
	}
	for _, section := range []string{"", "Acceptance criteria"} {
		cfg := issues.Config{RequiredSection: section}
		draft, err := renderReviewDraft(cfg, 1, 0, parsed.Findings[0], nil)
		if err != nil {
			t.Fatal(err)
		}
		outcome, err := issues.NewIntake(cfg, nil).Decide(issues.Draft{
			Text: issues.Text{Title: draft.Title.Markdown(), Body: draft.Body.Markdown()}, Kind: draft.Kind, Defect: draft.Defect,
		}, nil)
		if err != nil || outcome.Refused != "" {
			t.Fatalf("draft refused: %q (%v)", outcome.Refused, err)
		}
	}
}

// Reject a malformed result that remains ended forever instead of settling failed.
func TestReviewInvalidResultsSettleFailed(t *testing.T) {
	for _, role := range []string{reviewer, checker} {
		t.Run(role, func(t *testing.T) {
			f := setupReview(t)
			f.reviewPass()
			g := f.grant(reviewer, 1)
			body := strings.Replace(foundDefect, `"line":2`, `"line":99999999999999999999999`, 1)
			if role == checker {
				f.end(g, foundDefect)
				f.reviewPass()
				f.reviewPass()
				g = f.grant(checker, 2)
				body = strings.Replace(confirmedDefect, `"finding":"1"`, `"finding":"99"`, 1)
			}
			f.end(g, body)
			f.reviewPass()
			a, err := f.store.Attempt(t.Context(), g.ID)
			if err != nil || a.State != measures.StateSettled || a.Outcome != measures.OutcomeFailed || len(f.gh.outputs) != 0 {
				t.Fatalf("invalid result: %+v (%v), posts %d", a, err, len(f.gh.outputs))
			}
		})
	}
}

// A Review pass without its own role must preserve WorkItem demand.
func TestReviewLeavesWorkItemDemand(t *testing.T) {
	f := setupReview(t)
	f.repo.prs[0].Author.ID = 999
	if err := f.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: f.key.ID, Role: planner, Profile: "fixture/plan/high"},
		Slots: map[string]int{"agent": 1},
	}); err != nil {
		t.Fatal(err)
	}
	f.reviewPass()
	f.grant(planner, 1)
}

// Priority affects grant order across available jobs.
func TestReviewPriority(t *testing.T) {
	f := setupReview(t)
	f.repo.fieldValues = map[string]string{"Priority": "p0"}
	if !f.facts().P0 {
		t.Fatal("fixture is not top priority")
	}
	other := controlplane.IssueKey(1)
	if _, err := f.store.Write(t.Context(), other, controlplane.Change{Data: json.RawMessage(`{"issue":1}`)}); err != nil {
		t.Fatal(err)
	}
	if err := f.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: other.ID, Role: planner, Profile: "fixture/plan/high"},
		Slots: map[string]int{"agent": 1},
	}); err != nil {
		t.Fatal(err)
	}
	f.reviewPass()
	f.grant(reviewer, 1)
}

// A context line is not an added line, and an incomplete hunk cannot cap a block.
func TestReviewAddedLines(t *testing.T) {
	patch := "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -10,3 +10,4 @@\n context\n-old\n+new\n+second\n end\n"
	lines, readable := reviewAddedLines(patch)
	if !readable || len(lines["main.go"]) != 2 || !lines["main.go"][11] || !lines["main.go"][12] {
		t.Fatalf("added lines = %v, readable %t", lines, readable)
	}
	if _, readable := reviewAddedLines(strings.TrimSuffix(patch, " end\n")); readable {
		t.Fatal("truncated hunk was readable")
	}
}

// A permanently unrenderable round settles once and is never rendered again.
func TestReviewRenderRefusalSettles(t *testing.T) {
	f := setupReview(t)
	f.gh.renderError = github.ErrReviewTooLong
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.end(g, noFindings)
	f.reviewPass()
	a, err := f.store.Attempt(t.Context(), g.ID)
	if err != nil || a.State != measures.StateSettled || a.Outcome != measures.OutcomeFailed {
		t.Fatalf("render failure = %+v (%v)", a, err)
	}
	f.reviewPass()
	f.noGrant()
	if len(f.gh.outputs) != 1 {
		t.Fatalf("render called %d times", len(f.gh.outputs))
	}
}

// A missing or foreign ReviewInput cannot identify a result to apply.
func TestReviewRejectsInvalidInput(t *testing.T) {
	for _, input := range []*controlplane.ReviewInput{nil, {PR: 999}, {PR: 42, Plan: 999}, {PR: 42, Risky: true}} {
		f := setupReview(t)
		f.reviewPass()
		f.leases.WithdrawReview(f.key.ID)
		a, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
			WorkItem: f.key.ID, Role: reviewer, Profile: "fixture/plan/high", StartHead: "head", ReviewInput: input,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.store.EndAttempt(t.Context(), a.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Body: []byte(noFindings)}); err != nil {
			t.Fatal(err)
		}
		f.reviewPass()
		a, err = f.store.Attempt(t.Context(), a.ID)
		if err != nil || a.State != measures.StateSettled || a.Outcome != measures.OutcomeFailed || len(f.gh.outputs) != 0 {
			t.Fatalf("invalid input result = %+v (%v)", a, err)
		}
	}
}

// Reject reviving a carried ordinary approval when a later risky round
// rejected the rebased head and the risk label is subsequently removed.
func TestReviewClassChangeCannotReviveCarriedApproval(t *testing.T) {
	f := setupReview(t, "[risk]\nlabel = \"risk/changed\"")
	f.reviewPass()
	f.end(f.grant(reviewer, 1), noFindings)
	f.reviewPass()
	f.moveReviewHead(controlplane.RebaseRole, "new")
	f.reviewPass()
	f.end(f.grant(rechecker, 3), `{"verdict":"holds","reason":"The change holds."}`)
	f.reviewPass()
	if f.facts().verdict() != review.Approve {
		t.Fatal("missing carried approval")
	}
	// The earlier comparison is unavailable, so the later-round cap cannot
	// demote the risky review's verified blocker.
	f.gh.compareFailure = "head"
	f.repo.prs[0].Labels = []string{"risk/changed"}
	f.reviewPass()
	f.end(f.grant(riskyReviewer, 4), foundDefect)
	f.reviewPass()
	f.reviewPass()
	f.end(f.grant(checker, 5), confirmedDefect)
	f.reviewPass()
	if f.facts().verdict() != review.Changes {
		t.Fatal("missing risky rejection")
	}
	f.repo.prs[0].Labels = nil
	facts := f.facts()
	if facts.CarriedReview != nil || facts.verdict() != "" || reviewInForce(facts, "new") != nil {
		t.Fatal("obsolete carried approval revived")
	}
	f.reviewPass()
	check := f.gh.checks[len(f.gh.checks)-1]
	if check.Status != "queued" {
		t.Fatalf("review check = %+v, want queued", check)
	}
	f.grant(reviewer, 6)
}

// Reject exempting a carried follow-up from the later-round cap just
// because it names an earlier finding.
func TestReviewLaterRoundCapsCarriedFollowup(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	f.end(f.grant(reviewer, 1), foundDefect)
	f.reviewPass()
	f.reviewPass()
	f.end(f.grant(checker, 2), strings.Replace(confirmedDefect, "ordinary", "operator", 1))
	f.reviewPass()
	if f.facts().verdict() != review.Approve {
		t.Fatal("first finding was not a follow-up")
	}
	f.repo.prs[0].HeadOID = "new"
	f.reviewPass()
	f.end(f.grant(reviewer, 3), strings.Replace(foundDefect, `"carries":null`, `"carries":"1"`, 1))
	f.reviewPass()
	f.reviewPass()
	f.end(f.grant(checker, 4), confirmedDefect)
	f.reviewPass()
	finding := f.gh.outputs[1].Findings[0]
	if f.facts().verdict() != review.Approve || finding.Disposition != review.FollowUp || !finding.Capped {
		t.Fatalf("carried follow-up became a block: %+v", finding)
	}
}

type reviewAdmission struct {
	materialSource
	denied string
}

func (m reviewAdmission) HeadAdmitted(ctx context.Context, key controlplane.Key, branch, head string) (bool, error) {
	if head == m.denied {
		return false, nil
	}
	return m.materialSource.HeadAdmitted(ctx, key, branch, head)
}

// A previous head admitted by an account that is no longer trusted must
// not supply raw comparison material or a re-check lease after restart.
func TestReviewRevokedEarlierHeadAdmission(t *testing.T) {
	for _, role := range []string{implementer, controlplane.RebaseRole} {
		t.Run(role, func(t *testing.T) {
			f := setupReview(t)
			f.reviewPass()
			f.end(f.grant(reviewer, 1), noFindings)
			f.reviewPass()
			f.moveReviewHead(role, "new")
			f.r = reviewController{
				reconciler: newReconciler(f.store, f.leases, f.budget, f.gh, f.repo, reviewAdmission{materialSource: f.material, denied: "head"}, nil),
				reviewRepo: f.gh, settle: f.store.SettleApplied,
			}
			f.gh.comparisons = nil
			f.reviewPass()
			g := f.grant(reviewer, 3)
			assertAdmitted := func(g controlplane.LeaseGrant) {
				t.Helper()
				if _, hasEarlier := g.Files["earlier.patch"]; hasEarlier || g.ReviewedHead != "" {
					t.Fatalf("lease includes revoked head: %+v", g)
				}
			}
			assertAdmitted(g)
			f.end(g, foundDefect)
			f.reviewPass()
			f.reviewPass()
			g = f.grant(checker, 4)
			assertAdmitted(g)
			f.end(g, confirmedDefect)
			f.reviewPass()
			for _, pair := range f.gh.comparisons {
				if pair[0] == "head" {
					t.Fatalf("revoked earlier head was compared: %v", f.gh.comparisons)
				}
			}
		})
	}
}

// An approval with an open decision files one design draft after merge,
// whether or not the round needed a checker.
func TestReviewFilesOpenDecision(t *testing.T) {
	for _, withFinding := range []bool{false, true} {
		t.Run(fmt.Sprint(withFinding), func(t *testing.T) {
			f := setupReview(t)
			filer := &reviewFiler{}
			f.r.filer = filer
			const decision = "Should a retry use the current revision or the recorded one?"
			body := noFindings
			if withFinding {
				body = foundDefect
			}
			body = strings.Replace(body, `"open_decision":null`, fmt.Sprintf(`"open_decision":%q`, decision), 1)
			f.reviewPass()
			f.end(f.grant(reviewer, 1), body)
			f.reviewPass()
			if withFinding {
				f.reviewPass()
				f.end(f.grant(checker, 2), strings.Replace(confirmedDefect, "ordinary", "operator", 1))
				f.reviewPass()
			}
			if f.facts().verdict() != review.Approve || len(filer.batches) != 0 {
				t.Fatal("decision blocked or was filed before merge")
			}
			f.repo.prs[0].State = "MERGED"
			f.repo.state = "CLOSED"
			for range 3 {
				f.reviewPass()
			}
			if len(filer.batches) != 1 {
				t.Fatalf("filing batches = %+v", filer.batches)
			}
			batch := filer.batches[0]
			want := 1
			if withFinding {
				want++
			}
			if batch.Source != 42 || batch.Home != issueNumber || len(batch.Drafts) != want {
				t.Fatalf("batch = %+v", batch)
			}
			draft := batch.Drafts[0]
			if draft.Kind != "design" || draft.Key != "review-1-decision" || draft.Defect || !strings.Contains(draft.Body.Markdown(), decision) {
				t.Fatalf("decision draft = %+v", draft)
			}
			cfg, _, _ := f.store.Target()
			outcome, err := issues.NewIntake(cfg.Intake, nil).Decide(issues.Draft{Text: issues.Text{Title: draft.Title.Markdown(), Body: draft.Body.Markdown()}, Kind: draft.Kind}, nil)
			if err != nil || outcome.Refused != "" {
				t.Fatalf("intake refused decision draft: %+v (%v)", outcome, err)
			}
		})
	}
}

// Both judging roles keep their last eligible profile when an earlier
// independent profile returns to pace between rounds.
func TestReviewKeepsIndependentProfiles(t *testing.T) {
	f := setupReview(t)
	f.moveReviewHead(debugger, "authored")
	reset := f.now.Add(time.Minute)
	if err := f.budget.RecordReading(t.Context(), "primary", f.now, agent.PlanUsage{Limits: []agent.LimitRow{
		{Window: agent.WindowWeekly, Used: 100, ResetsAt: reset},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.budget.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.reviewPass()
	g := f.grant(reviewer, 2)
	if g.Profile != "alternate/plan/low" {
		t.Fatalf("initial reviewer = %s", g.Profile)
	}
	f.end(g, foundDefect)
	f.reviewPass()
	f.reviewPass()
	g = f.grant(checker, 3)
	if g.Profile != "alternate/plan/low" {
		t.Fatalf("initial checker = %s", g.Profile)
	}
	f.end(g, confirmedDefect)
	f.reviewPass()
	f.now = reset
	if _, err := f.budget.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.moveReviewHead(debugger, "next")
	f.reviewPass()
	g = f.grant(reviewer, 5)
	if g.Profile != "alternate/plan/low" {
		t.Fatalf("reviewer switched from eligible profile: %s", g.Profile)
	}
	f.end(g, strings.Replace(foundDefect, `"carries":null`, `"carries":"1"`, 1))
	f.reviewPass()
	f.reviewPass()
	g = f.grant(checker, 6)
	if g.Profile != "alternate/plan/low" {
		t.Fatalf("checker switched from eligible profile: %s", g.Profile)
	}
}

// The design draft obeys the same optional acceptance-section contract as a
// finding draft, with the target's exact configured section name.
func TestReviewDecisionSection(t *testing.T) {
	for _, section := range []string{"", "Acceptance criteria"} {
		cfg := issues.Config{RequiredSection: section}
		draft, err := renderReviewDecisionDraft(cfg, Review{PR: 42, Generation: 1}, "Which revision should a retry use?")
		if err != nil {
			t.Fatal(err)
		}
		outcome, err := issues.NewIntake(cfg, nil).Decide(issues.Draft{
			Text: issues.Text{Title: draft.Title.Markdown(), Body: draft.Body.Markdown()}, Kind: draft.Kind,
		}, nil)
		if err != nil || outcome.Refused != "" || (section != "" && !issues.HasSection(draft.Body.Markdown(), section)) {
			t.Fatalf("draft = %+v, intake = %+v (%v)", draft, outcome, err)
		}
	}
}
