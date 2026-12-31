package control

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const emptyScout = `{"searched":["similar code"],"candidates":[]}`

// The three first-review crossings include shared charges and an abandoned
// author attempt. Only the successful delivery anchors the review.
func TestCeilingFirstDeliveryReview(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cost    float64
		lost    bool
		rebases bool
	}{
		{name: "760", cost: 5.24},
		{name: "583", cost: 5.29},
		{name: "1469", cost: 6, lost: true},
		{name: "verified rebase before scout", cost: 6, rebases: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h, head := firstCeilingDelivery(t, emptyScout, jobstest.ReviewResultJSON(ledger.OutcomeApprove))
			delivery := decidetest.Implemented(head, tc.cost-1)
			delivery.Started = time.Now().Add(-time.Minute)
			split := decidetest.DoneRow(config.RoleTriager, decidetest.WithCost(1), decidetest.WithStarted(delivery.Started.Add(-time.Second)))
			if tc.lost {
				split.Role, split.Outcome = config.RoleImplementer, ledger.OutcomeAbandoned
			}
			f.record(split, delivery)
			if tc.rebases {
				f.repo.Commit("main", map[string]string{"new-base.txt": "advanced\n"}, "advance the default branch")
				f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 1, "failure" })
				f.replanStep(decide.ActRebase)
				if got := f.issueBranchHead(); got == head {
					t.Fatal("rebase did not deliver a successor")
				}
				f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 0, "success" })
				f.reopenStore()
			}
			f.replanStep(decide.ActScout)
			f.reopenStore()
			f.replanStep(decide.ActReview)
			if rows := f.postedReviews(); len(h.specs) != 2 || len(rows) != 1 || rows[0].Verdict != ledger.OutcomeApprove {
				t.Fatalf("model calls = %d, ledger = %s, reviews = %+v", len(h.specs), f.outcomes(), rows)
			}
			a := f.document().Ledger.Last()
			if a.DeliveryGrant == nil || a.DeliveryGrant.Sequence.Route != issues.FirstReview ||
				a.DeliveryGrant.Sequence.Anchor != ledger.TimeKey(delivery.Started) {
				t.Fatalf("review did not bind to the delivered author: %+v", a)
			}
		})
	}
}

func firstCeilingDelivery(t *testing.T, results ...string) (*fixture, *scriptedReviewer, string) {
	t.Helper()
	f, h := replanFixture(t, results)
	return f, h, setupFirstCeilingDelivery(f)
}

func setupFirstCeilingDelivery(f *fixture) string {
	f.t.Helper()
	cfg := f.s.config()
	cfg.Limits.RescopeAt, cfg.Limits.SpendCap = issues.DefaultIssueLimits().RescopeAt, issues.DefaultIssueLimits().SpendCap
	cfg.Limits.AttemptTimeout.Duration = time.Minute
	cfg.Roles[config.RoleScout] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	cfg.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1}
	head := f.approvedPR(write(f.t, "first.go"))
	f.clearReviews()
	return head
}

func TestCeilingFirstDeliveryAdvisoryExhaustion(t *testing.T) {
	const invalid = `{"searched":["similar code"],"candidates":[{"added":{"path":"missing.go","line":1,"lines":1},"does":"review","sites":[{"at":{"path":"missing.go","line":2,"lines":1}}]}]}`
	for _, tc := range []struct {
		name   string
		cost   float64
		rebase bool
	}{
		{name: "at ceiling", cost: 5.24},
		{name: "below ceiling", cost: 1},
		{name: "clean rebase before retry", cost: 5.24, rebase: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h, head := firstCeilingDelivery(t, invalid, invalid, invalid, invalid, jobstest.ReviewResultJSON(ledger.OutcomeApprove))
			delivery := decidetest.Implemented(head, tc.cost)
			delivery.Started = time.Now().Add(-time.Minute)
			f.record(delivery)
			f.replanStep(decide.ActScout)
			if tc.rebase {
				f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
				f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 1, "failure" })
				f.replanStep(decide.ActRebase)
				if successor := f.issueBranchHead(); successor == head {
					t.Fatal("the clean rebase did not land")
				} else {
					head = successor
				}
				f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 0, "success" })
			}
			f.reopenStore()
			f.replanStep(decide.ActScout)
			f.replanStep(decide.ActReview)
			doc := f.document()
			last := doc.Ledger.IncompleteArchitecture(head, time.Time{})
			if last == nil || !last.Refused || last.DeliveryGrant == nil || last.DeliveryGrant.Slot != 2 ||
				doc.Ledger.Last().Outcome != ledger.OutcomeApprove || len(h.specs) != 5 {
				t.Fatalf("advisory exhaustion = %+v, calls = %d, ledger = %s", last, len(h.specs), f.outcomes())
			}
			briefHas(t, h.specs[4].Brief, []string{"Incomplete architectural review", issue.Neutralise(last.Detail)}, nil)
			f.replanStep(decide.ActMerge)
		})
	}
}

// Reject staging a clean rebase after its checks if the issue was held or
// acquired a blocker while the checks were running.
func TestCeilingCleanRebaseRechecksBeforeStaging(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*githubtest.State)
	}{
		{
			name: "hold",
			edit: func(st *githubtest.State) {
				st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
			},
		},
		{
			name: "blocker",
			edit: func(st *githubtest.State) {
				st.Blockers = []github.Issue{{Number: 88, State: "open"}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h, head := firstCeilingDelivery(t)
			delivery := decidetest.Implemented(head, 5.24)
			delivery.Started = time.Now().Add(-time.Minute)
			f.record(delivery)
			f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
			f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 1, "failure" })
			o, err := f.s.reader.Read(t.Context(), 7)
			if err != nil {
				t.Fatal(err)
			}
			act := f.s.cascade().Derive(o.Facts)
			if act.Kind != decide.ActRebase || act.Delivery == nil {
				t.Fatalf("next = %+v, want a bound rebase", act)
			}
			m := jobFunc(func(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
				update, err := act.Job.Run(ctx, c, o)
				f.edit(tc.edit)
				return update, err
			})
			run := f.s.perform(m, o)
			result := make(chan error, 1)
			if err := f.s.startFree(t.Context(), o, act, decide.JobName(o.Facts, act.Kind), func(ctx context.Context, j *attempt.Job) error {
				err := run(ctx, j)
				result <- err
				return err
			}); err != nil {
				t.Fatal(err)
			}
			f.s.inflight.Wait()
			select {
			case err := <-result:
				if !errors.Is(err, issue.ErrDeliveryReobserve) {
					t.Fatalf("rebase returned %v, want fresh observation", err)
				}
			default:
				t.Fatal("rebase job did not run")
			}
			if doc := f.document(); f.issueBranchHead() != head || doc.Push != nil || len(doc.Running) != 0 || len(h.specs) != 0 {
				t.Fatalf("rebase changed the held or blocked delivery, ledger = %s", f.outcomes())
			}
		})
	}
}

// Reject replaying a staged rebase while a new blocker is open, and losing
// the same grant on restart while the push is still outstanding.
func TestCeilingCleanRebaseRecoversStagedGrant(t *testing.T) {
	f, _ := setupReplanFixture(newSerialFiling(t), nil)
	head := setupFirstCeilingDelivery(f)
	delivery := decidetest.Implemented(head, 5.24)
	delivery.Started = time.Now().Add(-time.Minute)
	f.record(delivery)
	base := f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
	f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 1, "failure" })
	marker, _ := f.stallPush(false)
	gitwstest.CancelAt(t, marker, nil, func(ctx context.Context) error {
		if err := f.s.reconcile(ctx, 7); err != nil {
			return err
		}
		f.s.inflight.Wait()
		return ctx.Err()
	})
	doc := f.document()
	successor, pending := doc.PendingHead()
	a := doc.Ledger.Last()
	if !pending || f.issueBranchHead() != head || a.DeliveryGrant == nil || a.DeliveryGrant.Member.Stage != issues.SpendRebase ||
		a.RebaseJob == nil || a.RebaseJob.Base != base || a.RebaseJob.From != head {
		t.Fatalf("the interrupted push did not retain its grant and lease: %+v", a)
	}

	t.Setenv("KINDLING_TEST_PUSH_STALL", "")
	f.reopenStore()
	f.edit(func(st *githubtest.State) { st.Blockers = []github.Issue{{Number: 88, State: "open"}} })
	f.must()
	if f.issueBranchHead() != head || f.document().Push == nil {
		t.Fatal("the blocked push did not stay pending")
	}
	f.edit(func(st *githubtest.State) { st.Blockers = nil })
	f.must()
	if doc := f.document(); f.issueBranchHead() != successor || doc.Push != nil || len(doc.Ledger.Attempts) != 2 {
		t.Fatalf("push did not settle exactly once after the blocker closed, ledger = %s", f.outcomes())
	}
}

// Reject applying the ceiling's blocker rule to an ordinary PR review.
func TestFirstDeliveryBelowCeilingReviewsWithUnrecordedBlocker(t *testing.T) {
	f, h, head := firstCeilingDelivery(t, jobstest.ReviewResultJSON(ledger.OutcomeApprove))
	f.s.config().Architecture.MinAdded = 1000
	delivery := decidetest.Implemented(head, 1)
	delivery.Started = time.Now().Add(-time.Minute)
	f.record(delivery)
	f.edit(func(st *githubtest.State) { st.Blockers = []github.Issue{{Number: 88, State: "open"}} })
	f.replanStep(decide.ActReview)
	if len(h.specs) != 1 || f.document().Ledger.Last().Outcome != ledger.OutcomeApprove {
		t.Fatalf("ordinary review was refused, calls = %d, ledger = %s", len(h.specs), f.outcomes())
	}
}

// Reject buying a fresh stage at the ceiling when the previous build already
// ran the stage below it and left a failed attempt without a delivery stamp.
func TestCeilingFirstDeliveryReplaysUnboundAttempts(t *testing.T) {
	for _, role := range []string{config.RoleReviewer, config.RoleScout} {
		t.Run(role, func(t *testing.T) {
			f, h, head := firstCeilingDelivery(t, emptyScout)
			if role == config.RoleReviewer {
				f.s.config().Architecture.MinAdded = 1000
			}
			delivery := decidetest.Implemented(head, 4.90)
			delivery.Started = time.Now().Add(-time.Minute)
			failed := ledger.Attempt{Role: role, Head: head, Outcome: ledger.OutcomeFailed, Started: delivery.Started.Add(time.Second), Cost: 0.20}
			if role == config.RoleScout {
				failed.Trigger = issue.ScoutAdded
			}
			f.record(delivery, failed)
			f.reopenStore()
			if role == config.RoleReviewer {
				if act := f.next(); act.Kind != decide.ActDiagnose || len(h.specs) != 0 {
					t.Fatalf("failed unbound reviewer left a grant: next = %+v, calls = %d", act, len(h.specs))
				}
				return
			}
			f.replanStep(decide.ActScout)
			if a := f.lastAttempt(config.RoleScout); a.Outcome != ledger.OutcomeDone || a.DeliveryGrant == nil || a.DeliveryGrant.Slot != 2 {
				t.Fatalf("first scout grant after the upgrade = %+v, want slot 2", a.DeliveryGrant)
			}
		})
	}
}

// A completed rebase can have two charged turns and one delivered head.
// Reject releasing another rebase slot or losing the review on the folded push.
func TestCeilingFirstDeliveryFoldedRebase(t *testing.T) {
	const done = `{"status":"done","drafts":[],"change":"mechanical","owners":[],"repairs":[]}`
	for _, another := range []bool{false, true} {
		name := "review successor"
		if another {
			name = "second rebase"
		}
		t.Run(name, func(t *testing.T) {
			f, h, head := firstCeilingDelivery(t, done, done, emptyScout, jobstest.ReviewResultJSON(ledger.OutcomeApprove))
			cfg := f.s.config()
			cfg.Commands.Check = []string{"bash", "-ec", "test -f repaired"}
			cfg.Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			cfg.Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			cfg.Models["two/c"] = config.Model{ID: "c", Family: "x", Price: agent.Price{Input: 10000}}
			h.scripts = []string{"printf 'package resolved\n' > first.go", "touch repaired"}
			delivery := decidetest.Implemented(head, 5.24)
			delivery.Started = time.Now().Add(-time.Minute)
			f.record(delivery)
			base := f.repo.Commit("main", map[string]string{"first.go": "package base\n"}, "conflict with the pull request")
			f.edit(func(st *githubtest.State) { st.Behind, st.PR.Mergeable, st.PR.MergeableState = 1, new(false), "dirty" })
			if another {
				f.replanStep(decide.ActRebase)
			} else {
				f.retryRebaseFixerGrantRead()
			}
			successor := f.issueBranchHead()
			resolver := f.lastAttempt(config.RoleResolver)
			if resolver.Outcome != ledger.OutcomeDone {
				t.Fatalf("resolver failed: %s (%s), launches = %d", resolver.Outcome, resolver.Detail, len(h.specs))
			}
			fixer := f.lastAttempt(config.RoleFixer)
			if successor == head || fixer.Head != successor || resolver.Cost <= 0 || fixer.Cost <= 0 ||
				resolver.DeliveryGrant == nil || resolver.DeliveryGrant.Member.Stage != issues.SpendResolver ||
				fixer.DeliveryGrant == nil || fixer.DeliveryGrant.Member.Stage != issues.SpendRebaseFixer ||
				resolver.RebaseJob == nil || fixer.RebaseJob == nil || !fixer.RebaseJob.Final ||
				!resolver.RebaseJob.Started.Equal(fixer.RebaseJob.Started) || fixer.RebaseJob.Base != base || fixer.RebaseJob.From != head {
				t.Fatalf("rebase successor = %s, resolver = %+v, fixer = %+v", successor, resolver, fixer)
			}
			f.reopenStore()
			if another {
				f.repo.Commit("main", map[string]string{"first.go": "package changed\n"}, "conflict again")
				if act := f.next(); act.Kind == decide.ActRebase {
					t.Fatalf("second rebase admitted: %+v", act)
				}
				return
			}
			f.edit(func(st *githubtest.State) { st.Behind, st.PR.Mergeable, st.PR.MergeableState = 0, nil, "" })
			f.replanStep(decide.ActScout)
			f.replanStep(decide.ActReview)
			if rows := f.postedReviews(); len(h.specs) != 4 || len(rows) != 1 || rows[0].Head != successor ||
				rows[0].Verdict != ledger.OutcomeApprove {
				t.Fatalf("model calls = %d, ledger = %s, reviews = %+v", len(h.specs), f.outcomes(), rows)
			}
		})
	}
}

func (f *fixture) retryRebaseFixerGrantRead() {
	f.t.Helper()
	ctx := f.t.Context()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		f.t.Fatal(err)
	}
	act := f.s.cascade().Derive(o.Facts)
	if act.Kind != decide.ActRebase || act.Delivery == nil {
		f.t.Fatalf("next = %+v, want a bound rebase", act)
	}
	run := f.s.perform(act.Job, o)
	fixerReads := 0
	err = f.s.startFree(ctx, o, act, decide.JobName(o.Facts, act.Kind), func(ctx context.Context, j *attempt.Job) error {
		verify := j.VerifyGrant
		j.VerifyGrant = func(ctx context.Context, a *ledger.Attempt) (jobs.GrantFacts, error) {
			if a.Role == config.RoleFixer {
				fixerReads++
				if fixerReads == 1 {
					f.edit(func(st *githubtest.State) { st.FailOn = "GET issues/7" })
				}
			}
			return verify(ctx, a)
		}
		return run(ctx, j)
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.s.inflight.Wait()
	if fixerReads != 2 {
		f.t.Fatalf("fixer grant read %d times, want one retry after the interrupted read", fixerReads)
	}
}

func TestCeilingFirstDeliveryRespectsStop(t *testing.T) {
	t.Run("existing hold", func(t *testing.T) {
		f, h, head := firstCeilingDelivery(t)
		started := time.Now().Add(-time.Minute)
		delivery := decidetest.Implemented(head, 5.24)
		delivery.Started = started
		f.record(delivery)
		requireNext(t, f, decide.ActScout)
		f.edit(func(st *githubtest.State) {
			st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
		})
		f.replanStep(decide.ActRecordHold)
		if len(h.specs) != 0 {
			t.Fatal("an existing hold did not stop the scout")
		}
	})
	t.Run("recorded resolution", func(t *testing.T) {
		f, h, head := firstCeilingDelivery(t)
		delivery := decidetest.Implemented(head, 5.24)
		delivery.Started = time.Now().Add(-time.Minute)
		f.record(delivery)
		requireNext(t, f, decide.ActScout)
		f.record(delivery, ledger.Attempt{
			Role:    config.RoleDiagnoser,
			Purpose: ledger.PurposeCeilingDiagnosis,
			Started: time.Now(),
			Outcome: ledger.OutcomeFailed,
			Detail:  "No verified decision",
		})
		f.replanStep(decide.ActEscalate)
		if len(h.specs) != 0 {
			t.Fatal("an already spent resolution did not stop the scout")
		}
	})
}

func TestCeilingFirstDeliveryRiskRaisesAllowance(t *testing.T) {
	f, h := riskFixture(t, riskyVerdict, jobstest.ReviewResultJSON(ledger.OutcomeApprove))
	f.s.setSlots(1)
	cfg := f.s.config()
	cfg.Limits.RescopeAt, cfg.Limits.SpendCap = issues.DefaultIssueLimits().RescopeAt, issues.DefaultIssueLimits().SpendCap
	delivery := decidetest.Implemented(f.issueBranchHead(), 6)
	delivery.Started = time.Now().Add(-time.Minute)
	f.record(delivery)
	f.replanStep(decide.ActJudgeRisk)
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil || o.Spend.Outcome != issues.BelowLimits || o.Spend.Ceiling != 10 || o.ReviewRole() != config.RoleRiskyReviewer {
		t.Fatalf("risk judgment left spend = %+v, role = %s, err = %v", o.Spend, o.ReviewRole(), err)
	}
	f.replanStep(decide.ActReview)
	if a := f.document().Ledger.Last(); a.Role != config.RoleRiskyReviewer || a.Outcome != ledger.OutcomeApprove || len(h.specs) != 2 {
		t.Fatalf("review = %+v, model calls = %d", a, len(h.specs))
	}
}

func TestCeilingFirstDeliveryChecksAndRejects(t *testing.T) {
	finding := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("first.go", 1, issue.GroundRegression, 0))
	for _, tc := range []struct {
		cost float64
		cap  float64
	}{
		{cost: 5.24, cap: 20},
		{cost: 4.24, cap: 20},
		{cost: 5.24, cap: 6},
	} {
		t.Run(fmt.Sprintf("cost %.2f cap %.0f", tc.cost, tc.cap), func(t *testing.T) {
			f, h, head := firstCeilingDelivery(t, finding, jobstest.ConfirmReview(finding))
			cfg := f.s.config()
			cfg.Architecture.MinAdded = 1000
			cfg.Limits.SpendCap.Ordinary = tc.cap
			cfg.Models["two/d"] = config.Model{ID: "d", Family: "y", Price: agent.Price{Input: 1e6}}
			delivery := decidetest.Implemented(head, tc.cost)
			delivery.Started = time.Now().Add(-time.Minute)
			f.record(delivery)
			f.replanStep(decide.ActReview)
			f.reopenStore()
			if tc.cap == 6 {
				if len(h.specs) != 1 || len(f.postedReviews()) != 0 {
					t.Fatalf("checker crossed the cap, launches = %d, ledger = %s", len(h.specs), f.outcomes())
				}
				f.must()
				assertHeld(t, f)
				return
			}
			checker := f.lastAttempt(config.RoleChecker)
			reviewer := f.lastAttempt(config.RoleReviewer)
			if checker.DeliveryGrant == nil || checker.DeliveryGrant.Member.Stage != issues.SpendChecker ||
				checker.DeliveryGrant.Predecessor != ledger.TimeKey(reviewer.Started) ||
				checker.Outcome != ledger.OutcomeVerified || reviewer.Outcome != ledger.OutcomeChanges || len(h.specs) != 2 {
				t.Fatalf("reviewer = %+v, checker = %+v, launches = %d", reviewer, checker, len(h.specs))
			}
			if next := f.next(); next.Kind == decide.ActImplement || next.Kind == decide.ActReview {
				t.Fatalf("rejection granted more delivery work: %+v", next)
			}
		})
	}
}

func TestCeilingFirstDeliveryRejectsReplayAndUnrelatedHead(t *testing.T) {
	f, h, head := firstCeilingDelivery(t, emptyScout)
	delivery := decidetest.Implemented(head, 5.24)
	delivery.Started = time.Now().Add(-time.Minute)
	f.record(delivery)
	f.replanStep(decide.ActScout)
	f.reopenStore()
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	grant := f.lastAttempt(config.RoleScout)
	for _, started := range []time.Time{grant.Started, time.Now()} {
		grant.Started = started
		err := spend.For(f.s.store, 7).WithDelivery(o.Snapshot).Grant(grant, f.s.config().Limits, jobs.GrantFacts{})
		if !errors.Is(err, issue.ErrDeliveryReobserve) || len(f.document().Running) != 0 {
			t.Fatalf("replayed scout grant %s: err = %v", started, err)
		}
	}
	f.repo.Commit(issue.BranchName(7), map[string]string{"later.go": "package manual\n"}, "push an unrelated rewrite")
	if next := f.next(); next.Kind != decide.ActDiagnose && next.Kind != decide.ActEscalate {
		t.Fatalf("unrelated head retained the allowance: %+v", next)
	}
	if len(h.specs) != 1 {
		t.Fatalf("scout replay launched %d calls", len(h.specs))
	}
}

func TestCeilingNarrowedDelivery(t *testing.T) {
	for _, tc := range []struct {
		name          string
		plannerTokens int64
		unsupported   bool
		reversal      bool
		retryRead     bool
	}{
		{name: "planner crosses", plannerTokens: 49, retryRead: true},
		{name: "author crosses", plannerTokens: 5},
		{name: "unquoted exclusion", plannerTokens: 49, unsupported: true},
		{name: "recorded requirement reversal", plannerTokens: 49, reversal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const findingText = "The obsolete scheduler assumes the facts never go stale."
			const exclusion = "A label change between selection and grant is outside this issue."
			decision := replanDecision(ledger.TriageChange, ledger.PrKeep)
			decision.ReplacementBody = exclusion + "\n\n**Done when:** Selection uses consistent queue facts."
			decision.Narrowing = &ledger.Narrowing{
				Obligation: priorPlanText,
				Finding:    findingText,
				Exclusion:  exclusion,
				Reason:     "The queue-time snapshot still meets the delivery requirement.",
				Remaining:  "Check that selection uses one queue snapshot.",
			}
			if tc.unsupported {
				decision.Narrowing.Exclusion = "Do nothing about the queue."
			}
			var reversal time.Time
			if tc.reversal {
				reversal = time.Now().Add(-10 * time.Minute).UTC()
				decision.Narrowing.Requirement = reversal.Format(time.RFC3339Nano)
			}
			f, h := replanFixture(t, []string{
				marshal(t, decision),
				planResult(t),
				replanDelivery,
				jobstest.ReviewResultJSON(ledger.OutcomeApprove),
			}, "", "", "printf 'queue facts\n' > queue.txt")
			cfg := f.s.config()
			cfg.Limits = decidetest.SpendLimits()
			cfg.Limits.Attempts, cfg.Limits.Triages, cfg.Limits.FiledDrafts = 2, 2, 20
			cfg.Limits.AttemptTimeout.Duration = time.Minute
			cfg.Risk.Label = "risk"
			f.edit(func(st *githubtest.State) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "risk"}) })
			cfg.Models["two/c"] = config.Model{ID: "c", Family: "x", Price: agent.Price{Input: 10000}}
			h.usage = [][]agent.Usage{{{Input: 19}}, {{Input: tc.plannerTokens}}, {{Input: 49}}, {{Input: 1}}}
			stop := decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Scope needs triage", What: "Scope needs triage"})
			head := f.seedReplan(ledger.OutcomeChanges, stop)
			rows := f.ledger()
			rows[0].Cost = 9.71
			for i := 1; i < len(rows); i++ {
				rows[i].Started = rows[0].Started.Add(time.Duration(i) * time.Minute)
			}
			reviewStarted := rows[2].Started
			if tc.reversal {
				rows[0].Cost, rows[2].Cost = 0, 9.71
				rows = slices.Insert(rows, 2, ledger.Attempt{
					Role:     ledger.RoleKindling,
					Outcome:  ledger.OutcomeReleased,
					Started:  reversal,
					Reversal: &ledger.RequirementReversal{Comment: github.Comment{Body: "Accept the selection-time boundary."}},
				})
			}
			f.record(rows...)
			f.clearReviews()
			f.seedReview(issue.Review{
				Head:                head,
				Verdict:             ledger.OutcomeChanges,
				Profile:             "two/d/low",
				Risky:               true,
				Started:             reviewStarted,
				CheckerStarted:      reviewStarted.Add(time.Second),
				RequirementRevision: reversal,
				Findings:            []issue.Finding{{Number: 1, Severity: issue.SeverityBlocking, Body: findingText, Verified: &issue.VerifiedFinding{}}},
			})
			o, err := f.s.reader.Read(t.Context(), 7)
			if err != nil || o.NarrowingTarget() == nil {
				t.Fatalf("no narrowing offered before triage, err = %v", err)
			}
			released := o.Snapshot
			released.Ledger.Attempts = append(slices.Clone(released.Ledger.Attempts), ledger.Attempt{
				Role:    ledger.RoleKindling,
				Outcome: ledger.OutcomeReleased,
				Started: time.Now(),
			})
			if released.NarrowingTarget() != nil {
				t.Fatal("a rejection from before release funded another narrowing")
			}
			spent := o.Snapshot
			spent.Ledger.Attempts = append(slices.Clone(spent.Ledger.Attempts), ledger.Attempt{
				Role:    ledger.RoleKindling,
				Outcome: ledger.OutcomeReplanned,
				Replan:  &ledger.ReplanCompletion{Narrowed: true},
			})
			if spent.NarrowingTarget() != nil {
				t.Fatal("a used narrowing was offered again")
			}
			f.replanStep(decide.ActTriage)
			if total := f.document().RecordedSpend(); math.Abs(total-9.90) > 1e-9 || !strings.Contains(h.specs[0].Brief, "One narrowed replan is available") {
				t.Fatalf("triage spend = %v or offer missing, brief = %s", total, h.specs[0].Brief)
			}
			f.replanStep(decide.ActUnblock)
			f.reopenStore()
			if used := f.document().Ledger.NarrowingUsed(); used == tc.unsupported {
				t.Fatalf("narrowing used = %t for unsupported = %t", used, tc.unsupported)
			}
			o, err = f.s.reader.Read(t.Context(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if o.NarrowingTarget() != nil {
				t.Fatal("already applied rewrite received another narrowing offer")
			}
			f.replanStep(decide.ActPlan)
			if tc.unsupported {
				if next := f.next(); next.Kind == decide.ActImplement {
					t.Fatalf("unsupported narrowing admitted after crossing: %+v", next)
				}
				return
			}
			if tc.retryRead {
				f.failNarrowedAuthorGrantRead(h)
			}
			f.replanStep(decide.ActImplement)
			f.reopenStore()
			f.replanStep(decide.ActReview)
			last := f.document().Ledger.Last()
			if last.DeliveryGrant == nil || last.DeliveryGrant.Sequence.Route != issues.NarrowedReplan ||
				last.Outcome != ledger.OutcomeApprove || len(h.specs) != 4 {
				t.Fatalf("narrowed review = %+v, calls = %d, ledger = %s", last, len(h.specs), f.outcomes())
			}
		})
	}
}

// Reject consuming the author slot when the observation failed before any
// launch was checkpointed.
func (f *fixture) failNarrowedAuthorGrantRead(h *scriptedReviewer) {
	f.t.Helper()
	ctx := f.t.Context()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		f.t.Fatal(err)
	}
	act := f.s.cascade().Derive(o.Facts)
	if act.Kind != decide.ActImplement || act.Delivery == nil {
		f.t.Fatalf("next = %+v, want the narrowed author grant", act)
	}
	run := f.s.perform(act.Job, o)
	result := make(chan error, 1)
	launches, attempts := len(h.specs), len(f.ledger())
	err = f.s.start(ctx, o, act, decide.JobName(o.Facts, act.Kind), func(ctx context.Context, j *attempt.Job) error {
		verify := j.VerifyGrant
		j.VerifyGrant = func(ctx context.Context, a *ledger.Attempt) (jobs.GrantFacts, error) {
			f.edit(func(st *githubtest.State) { st.FailOn = "GET issues/7" })
			return verify(ctx, a)
		}
		err := run(ctx, j)
		result <- err
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.s.inflight.Wait()
	select {
	case err := <-result:
		if !errors.Is(err, jobs.ErrGrantObservation) {
			f.t.Fatalf("author grant returned %v, want a failed observation", err)
		}
	default:
		f.t.Fatal("author job did not run")
	}
	if doc := f.document(); len(h.specs) != launches || len(doc.Running) != 0 || len(doc.Ledger.Attempts) != attempts {
		f.t.Fatalf("failed observation consumed the author grant, ledger = %s", f.outcomes())
	}
	f.reopenStore()
}
