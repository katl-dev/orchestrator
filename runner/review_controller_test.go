package runner

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type reviewRepository struct {
	*github.Client
	pr atomic.Pointer[github.PR]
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

type reviewIssues struct{ *github.Cache }

func (reviewIssues) Issue(_ context.Context, number int) (github.Issue, error) {
	return github.Issue{Number: number, State: "OPEN"}, nil
}

func (reviewIssues) OpenIssues() []github.Issue { return nil }

type reviewMaterial struct{}

func (reviewMaterial) IssueMaterial(context.Context, int, string) (admission.Material, error) {
	return admission.Material{Admitted: true}, nil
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
					"reviewer": profile("test"), "checker": profile("verify"), "risky-change-reviewer": profile("risky"),
				},
			}
			pacing, err := budget.New(sys.store, agents, nil, budget.Config{})
			if err != nil {
				t.Fatal(err)
			}
			controller, err := workitem.NewReviewController(sys.store, sys.leases, pacing, gh, reviewIssues{}, reviewMaterial{})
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
				checkStoredReviewResult(t, sys, r, attempt.ID, body, outcome)
				return attempt
			}

			found := run(1, "reviewer", findings, measures.OutcomeDone)
			checked := run(2, "checker", check, measures.OutcomeDone)
			sys.check(t, found.ID, measures.StateEnded)
			if reports := requestOnce(t, r).GetAttempts(); !slices.ContainsFunc(reports, func(report *apiv1.AttemptReport) bool {
				return report.GetAttemptId() == found.ID && report.GetResult() != nil
			}) {
				t.Fatal("runner stopped reporting the held reviewer result when it ran the checker")
			}
			if err := workitem.RecordReview(ctx, sys.store, 1, workitem.Review{
				Generation: found.Generation, Head: first, Verdict: review.Changes,
				Dispositions: []review.Disposition{"", review.Block},
			}); err != nil {
				t.Fatal(err)
			}
			next := pr
			next.HeadOID, next.Labels = later, []string{"risk/change"}
			gh.pr.Store(&next)
			for _, id := range []string{checked.ID, found.ID} {
				if _, err := sys.store.SettleApplied(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			run(3, "risky-change-reviewer", laterResult, tc.outcome)
		})
	}
}
