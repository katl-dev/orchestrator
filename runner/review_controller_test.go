package runner

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type reviewRepository struct {
	*github.Client
	pr    atomic.Pointer[github.PR]
	check atomic.Pointer[github.Check]
}

func (r *reviewRepository) BranchPullRequests(context.Context, string) ([]github.PR, error) {
	return []github.PR{*r.pr.Load()}, nil
}

func (*reviewRepository) AppAccountID(context.Context) (int64, error) {
	return 100, nil
}

func (*reviewRepository) ComparePatches(context.Context, string, string) ([]byte, error) {
	return []byte("+change"), nil
}

func (*reviewRepository) KeepReview(ctx context.Context, _ time.Time, _ string, _ int, _ string, _ github.ReviewOutput, post *github.ReviewRecord, scope github.Scope) (github.Progress, error) {
	post.Submitted, post.Create.ObjectID = true, 1
	return github.Progress{Done: true}, scope.Save(ctx)
}

func (*reviewRepository) ReviewHTMLURL(int, int64) string {
	return "https://github.com/o/r/pull/2#pullrequestreview-1"
}

func (*reviewRepository) LineAdded(context.Context, string, string, field.Location) (review.Added, error) {
	return review.OffAddedLines, nil
}

func (r *reviewRepository) KeepCheck(ctx context.Context, _ time.Time, intent *github.KeyedCreate, check github.Check, save func(context.Context) error) (github.Progress, error) {
	intent.ObjectID = 1
	r.check.Store(&check)
	return github.Progress{Done: true}, save(ctx)
}

type reviewIssues struct {
	*github.Cache
	repo *reviewRepository
}

func (reviewIssues) Issue(_ context.Context, number int) (github.Issue, error) {
	return github.Issue{Number: number, State: "OPEN"}, nil
}

func (reviewIssues) OpenIssues() []github.Issue { return nil }

func (r reviewIssues) PR(_ context.Context, number int) (github.PR, error) {
	if pr := r.repo.pr.Load(); pr != nil && pr.Number == number {
		return *pr, nil
	}
	return github.PR{}, github.ErrNotFound
}

type reviewMaterial struct{}

func (reviewMaterial) IssueMaterial(context.Context, int, string) (admission.Material, error) {
	return admission.Material{Admitted: true}, nil
}

func (m reviewMaterial) IssueMaterialFromSnapshot(ctx context.Context, issue github.Issue, readyLabel string) (admission.Material, error) {
	return m.IssueMaterial(ctx, issue.Number, readyLabel)
}

func (reviewMaterial) PRMaterial(context.Context, int, string, string) (admission.Material, error) {
	return admission.Material{Admitted: true}, nil
}

func (reviewMaterial) HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error) {
	return true, nil
}

// A controller that omits result context can appear correct up to the grant
// while the real runner rejects a valid check or a citation from a later round.
func TestRunnerAcceptsReviewControllerLeases(t *testing.T) {
	bin := buildHarnessExecutable(t)
	for _, tc := range []struct {
		name, carries string
		outcome       measures.Outcome
	}{
		{"valid earlier finding", `"1"`, measures.OutcomeDone},
		{"out of range finding", `"2"`, measures.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sys := startLeaseSystem(t, "[risk]\nlabel = \"risk/change\"\n")
			key := controlplane.IssueKey(1)
			if _, err := sys.store.Write(ctx, key, controlplane.Change{Phase: "admitted", Data: json.RawMessage(`{"issue":1}`), Cause: "fixture"}); err != nil {
				t.Fatal(err)
			}

			repo := testRepo(t)
			first := repo.commit(t, "review-first", map[string]string{"part.txt": "first\n"})
			later := repo.commit(t, "review-later", map[string]string{"part.txt": "later\n"})
			gh := &reviewRepository{}
			pr := github.PR{Number: 2, State: "OPEN", HeadRef: workitem.Branch(1), BaseRef: "main", BaseOID: repo.main, HeadOID: first, Author: github.Actor{ID: 100}}
			gh.pr.Store(&pr)

			unconfirmed := reviewerFinding("null")
			confirmed := strings.Replace(unconfirmed, `"elsewhere":[]`, `"elsewhere":`+checkedSite, 1)
			findings := reviewBody(unconfirmed, confirmed)
			check := checkerBody(checkedFinding("2", checkedSite, "null"),
				`{"finding":"1","holds":"no","reason":"The caller accepts empty input.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}`)
			laterResult := reviewerBody(tc.carries)
			profile := func(harness string) []agent.Profile {
				return []agent.Profile{{Harness: harness, Model: "m", Effort: "default"}}
			}
			agents := &agent.Config{
				Models: map[string]string{"test/m": "model-a", "verify/m": "model-a", "risky/m": "model-a"},
				Roles: map[string][]agent.Profile{
					"reviewer":              profile("test"),
					"checker":               profile("verify"),
					"risky-change-reviewer": profile("risky"),
				},
			}
			pacing, err := budget.New(sys.store, agents, nil, budget.Config{})
			if err != nil {
				t.Fatal(err)
			}
			controller, err := workitem.NewReviewController(sys.store, sys.leases, pacing, gh, reviewIssues{repo: gh}, reviewMaterial{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			cfg := runnerConfig(t, sys.client, "a-token", fake.New(bin, resultScript(t, findings)))
			cfg.Agent = agents
			cfg.Harnesses["verify"] = fake.New(bin, resultScript(t, check))
			cfg.Harnesses["risky"] = fake.New(bin, resultScript(t, laterResult))
			cfg.Labels = append(cfg.Labels, "test", "verify", "risky")
			r := testRunner(t, cfg)

			controllerDone := make(chan struct{})
			go func() {
				defer close(controllerDone)
				controller.Run(ctx)
			}()
			defer func() {
				cancel()
				waitFor(t, controllerDone)
			}()
			run := func(generation int, role, body string, outcome measures.Outcome) controlplane.AttemptRecord {
				t.Helper()
				var attempt controlplane.AttemptRecord
				waitUntil(t, role+" grant", func() bool {
					syncOnce(t, r)
					attempts, err := sys.store.WorkItemAttempts(ctx, key.ID)
					if err != nil {
						t.Fatal(err)
					}
					if len(attempts) < generation {
						return false
					}
					if len(attempts) != generation || attempts[generation-1].Role != role {
						t.Fatalf("attempts = %+v, want %s at generation %d", attempts, role, generation)
					}
					attempt = attempts[generation-1]
					return true
				})
				waitForAttempts(t, r)
				uploadOnce(t, r)
				syncOnce(t, r)
				stored, err := sys.store.Attempt(ctx, attempt.ID)
				if err != nil {
					t.Fatal(err)
				}
				if stored.Outcome != outcome || string(stored.Result) != body {
					t.Fatalf("stored review = %s %s, want %s %s", stored.Outcome, stored.Result, outcome, body)
				}
				return attempt
			}

			found := run(1, "reviewer", findings, measures.OutcomeDone)
			if reports := requestOnce(t, r).GetAttempts(); !slices.ContainsFunc(reports, func(report *apiv1.AttemptReport) bool {
				return report.GetAttemptId() == found.ID && report.GetResult() != nil
			}) {
				t.Fatal("runner stopped reporting the held reviewer result before verification")
			}
			checked := run(2, "checker", check, measures.OutcomeDone)
			waitUntil(t, "recorded round settled", func() bool {
				for _, id := range []string{checked.ID, found.ID} {
					attempt, err := sys.store.Attempt(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					if attempt.State != measures.StateSettled {
						return false
					}
					if attempt.Outcome != measures.OutcomeDone {
						t.Fatalf("review attempt %s settled %s", id, attempt.Outcome)
					}
				}
				return true
			})
			next := pr
			next.HeadOID, next.Labels = later, []string{"risk/change"}
			gh.pr.Store(&next)
			sys.store.Requeue(key)
			run(3, "risky-change-reviewer", laterResult, tc.outcome)
		})
	}
}

// Reject a controller lease that leaves out the reviewed head, collides with
// the runner's comparison files, or fails to apply the runner's holds result.
func TestRunnerAcceptsRecheckControllerLease(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sys := startLeaseSystem(t)
	key := controlplane.IssueKey(1)
	if _, err := sys.store.Write(ctx, key, controlplane.Change{Phase: "admitted", Data: json.RawMessage(`{"issue":1}`), Cause: "fixture"}); err != nil {
		t.Fatal(err)
	}
	repo := testRepo(t)
	reviewed, current, _ := recheckHeads(t, repo)
	base := strings.TrimSpace(fixtureGit(t, repo.source, "rev-parse", "main"))
	branch := workitem.Branch(1)
	gh := &reviewRepository{}
	gh.pr.Store(&github.PR{
		Number:  2,
		State:   "OPEN",
		HeadRef: branch,
		BaseRef: "main",
		BaseOID: base,
		HeadOID: current,
		Author:  github.Actor{ID: 100},
	})

	source, err := sys.store.GrantAttempt(ctx, controlplane.Grant{
		Runner:      "a",
		WorkItem:    key.ID,
		Role:        "reviewer",
		StartHead:   reviewed,
		BriefPR:     2,
		BriefPRHead: reviewed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := sys.store.EndAttempt(ctx, source.ID, controlplane.AttemptResult{
		Outcome: measures.OutcomeDone,
		Body:    json.RawMessage(`{"summary":"Approved.","findings":[],"open_decision":null}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := workitem.RecordReview(ctx, sys.store, 1, workitem.Review{
		Generation: source.Generation,
		PR:         2,
		Head:       reviewed,
		Reviewer:   source.ID,
		Verdict:    review.Approve,
		Post:       github.ReviewRecord{Head: reviewed, Submitted: true, Create: github.KeyedCreate{ObjectID: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.store.SettleApplied(ctx, source.ID); err != nil {
		t.Fatal(err)
	}

	rebase, err := sys.store.GrantAttempt(ctx, controlplane.Grant{
		Runner:       "a",
		WorkItem:     key.ID,
		Role:         controlplane.RebaseRole,
		WritesBranch: true,
		Branch:       branch,
		StartHead:    reviewed,
		Inputs:       controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: base}},
	})
	if err != nil {
		t.Fatal(err)
	}
	push := controlplane.Push{AttemptID: rebase.ID, Number: 1, Replaces: reviewed, Commit: current, Kind: controlplane.PushPassing}
	if _, move, err := sys.store.RecordPush(ctx, push); err != nil || !move {
		t.Fatalf("record rebase push = %t (%v)", move, err)
	}
	if err := sys.store.RecordPushOutcome(ctx, rebase.ID, 1, controlplane.PushMoved); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sys.store.EndAttempt(ctx, rebase.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.store.SettleApplied(ctx, rebase.ID); err != nil {
		t.Fatal(err)
	}

	const body = `{"verdict":"holds","reason":"The change is identical."}`
	cfg := runnerConfig(t, sys.client, "a-token", fake.New(buildHarnessExecutable(t), resultScript(t, body)))
	cfg.Labels = append(cfg.Labels, "test")
	profiles := []agent.Profile{{Harness: "test", Model: "m", Effort: "default"}}
	cfg.Agent.Roles = map[string][]agent.Profile{"reviewer": profiles, "rechecker": profiles}
	pacing, err := budget.New(sys.store, cfg.Agent, nil, budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	controller, err := workitem.NewReviewController(sys.store, sys.leases, pacing, gh, reviewIssues{repo: gh}, reviewMaterial{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := testRunner(t, cfg)
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.Run(ctx)
	}()
	defer func() {
		cancel()
		waitFor(t, done)
	}()

	attempts := func() []controlplane.AttemptRecord {
		t.Helper()
		records, err := sys.store.WorkItemAttempts(ctx, key.ID)
		if err != nil {
			t.Fatal(err)
		}
		return records
	}
	waitUntil(t, "controller-built recheck grant", func() bool {
		syncOnce(t, r)
		return len(attempts()) > 2
	})
	records := attempts()
	if len(records) != 3 || records[2].Role != "rechecker" || records[2].ReviewedHead != reviewed {
		t.Fatalf("attempts = %+v, want one recheck of %s", records, reviewed)
	}
	waitForAttempts(t, r)
	uploadOnce(t, r)
	syncOnce(t, r)
	waitUntil(t, "settled recheck and its review check", func() bool {
		records := attempts()
		check := gh.check.Load()
		return records[2].State == measures.StateSettled && check != nil && check.Head == current && check.Conclusion == "success"
	})
	syncOnce(t, r)
	records = attempts()
	if len(records) != 3 || records[2].Outcome != measures.OutcomeDone ||
		records[2].Settlement != measures.SettlementApplied || string(records[2].Result) != body {
		t.Fatalf("attempts = %+v, want a settled holds recheck and no further attempt", records)
	}
}
