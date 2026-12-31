package workitem

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

const (
	retryReason   = "The fixture is available."
	retryGuidance = "Run the check on the new input."
	retryDecision = `{"action":"retry","reason":"` + retryReason + `","guidance":"` + retryGuidance + `","blocked_by":null,"release_dependants":null,"draft":null,"mode":null,"mode_reason":null,"pr_disposition":null,"evidence":null,"statement":null}`
)

func (f *fixture) triageWorkStop() controlplane.LeaseGrant {
	f.t.Helper()
	f.planFirst()
	author := f.grant(implementer, 2)
	f.sync(reportStop(f.t, author, "prerequisite", ""))
	f.pass()
	f.pass()
	return f.grant(triager, 3)
}

func (f *fixture) triagePlannerStop() controlplane.LeaseGrant {
	f.t.Helper()
	f.pass()
	plan := f.grant(planner, 1)
	f.sync(reportStop(f.t, plan, "prerequisite", ""))
	f.pass()
	f.pass()
	return f.grant(triager, 2)
}

func (f *fixture) reportTriage(grant controlplane.LeaseGrant, result string) {
	f.t.Helper()
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: harnessResult(f.t, result)})
	f.pass()
}

func (f *fixture) requireTriageCompletion(generation int64, want bool) {
	f.t.Helper()
	step := triageStep(generation) + ":complete"
	got, err := f.store.StepRecorded(f.t.Context(), f.key, step)
	if err != nil || got != want {
		f.t.Fatalf("%s recorded = %t, want %t (error %v)", step, got, want, err)
	}
}

func requireRetryBrief(t *testing.T, brief string) {
	t.Helper()
	for _, want := range []string{"## Triage guidance", retryReason, retryGuidance} {
		if !strings.Contains(brief, want) {
			t.Errorf("brief missing %q:\n%s", want, brief)
		}
	}
}

// Reject completing when demand is merely posted, and granting a second retry
// after a restart while the first grant is still open.
func TestWorkItemTriageRetryCompletesAfterGrant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		role    string
		verdict review.Verdict
	}{
		{name: "work stop", role: implementer},
		{name: "planner stop", role: planner},
		{name: "round limit", role: implementer, verdict: review.Changes},
		{name: "design verdict", role: implementer, verdict: review.Design},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, "[work]\nreview_rounds = 3\n")
			var triage controlplane.LeaseGrant
			switch {
			case tc.role == planner:
				triage = f.triagePlannerStop()
			case tc.verdict == "":
				triage = f.triageWorkStop()
			default:
				last := f.reviewStopFixture(true, tc.verdict)
				f.pass()
				triage = f.grant(triager, last+1)
			}
			f.reportTriage(triage, retryDecision)
			for range 2 {
				f.pass()
				f.requireTriageCompletion(triage.Generation, false)
				_, item := f.phase(ToTriage)
				if pendingTriage(item.TriageDecisions, false) == nil {
					t.Fatal("decision stopped pending before the grant")
				}
			}
			retry := f.grant(tc.role, triage.Generation+1)
			requireRetryBrief(t, retry.Brief)
			if tc.verdict == review.Design && !strings.Contains(retry.Brief, triageOpenDecision) {
				t.Fatalf("brief missing the review's open decision:\n%s", retry.Brief)
			}
			f.requireTriageCompletion(triage.Generation, false)
			f.restart()
			f.pass()
			f.requireTriageCompletion(triage.Generation, true)
			f.noGrant()
			f.requireAttempts(int(retry.Generation))
			f.pass()
			f.phase(AtWork)
			f.noGrant()
		})
	}
}

// Reject granting or leaving retry pending when a spike report merges between
// observations, and reject suppressing a retry for a merge already shown to triage.
func TestWorkItemTriageRetryObservesSpikeMerge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		priorMerge bool
	}{
		{name: "merge between observations"},
		{name: "merge shown to triage", priorMerge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupSpike(t)
			holds, err := decisions.New(f.store, holdtest.NewGitHub(), nil, decisions.Config{Prefix: "seter"})
			if err != nil {
				t.Fatal(err)
			}
			f.decisions = holds
			f.pass()
			author := f.grant(investigator, 1)
			f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: deliveryHead, Author: github.Actor{ID: botAccount}}}
			merge := func(at time.Time) {
				f.repo.prs[0].State = "MERGED"
				f.repo.prs[0].MergedAt = at
			}
			if tc.priorMerge {
				merge(f.now.Add(-time.Minute))
			}
			f.sync(reportStop(t, author, "prerequisite", ""))
			f.pass()
			f.pass()
			triage := f.grant(triager, 2)
			f.reportTriage(triage, retryDecision)
			f.pass()
			f.requireTriageCompletion(triage.Generation, false)

			if tc.priorMerge {
				retry := f.grant(investigator, 3)
				requireRetryBrief(t, retry.Brief)
				f.pass()
				f.requireTriageCompletion(triage.Generation, true)
				return
			}

			f.repo.afterBranchPullRequests = func() { merge(f.now) }
			f.pass()
			recorded, err := f.store.StepRecorded(t.Context(), f.key, triageStep(triage.Generation)+":superseded")
			if err != nil || !recorded {
				t.Fatalf("superseded step recorded = %t, error %v", recorded, err)
			}
			f.requireTriageCompletion(triage.Generation, false)
			f.noGrant()
			f.requireAttempts(2)
			f.pass()
			f.phase(Grooming)
			f.noGrant()
		})
	}
}

// Reject choosing the retry role from the pass's first issue observation.
func TestWorkItemTriageRetryUsesDispatchKind(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop string
		want string
	}{
		{name: "becomes a spike", stop: implementer, want: investigator},
		{name: "ceases to be a spike", stop: investigator, want: implementer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupSpike(t)
			spikeLabels := f.repo.liveLabels
			var triage controlplane.LeaseGrant
			if tc.stop == implementer {
				f.repo.liveLabels = nil
				triage = f.triageWorkStop()
			} else {
				f.pass()
				stop := f.grant(investigator, 1)
				f.sync(reportStop(t, stop, "prerequisite", ""))
				f.pass()
				f.pass()
				triage = f.grant(triager, 2)
			}
			f.reportTriage(triage, retryDecision)
			f.pass() // Post the retry demand under the original issue kind.

			row, item := f.phase(ToTriage)
			facts := f.ciFacts(item)
			if tc.want == investigator {
				f.repo.liveLabels = spikeLabels
			} else {
				f.repo.liveLabels = nil
			}
			cfg, commit, _ := f.store.Target()
			if _, err := f.advance(t.Context(), f.key, row, item, facts, cfg, commit, nil); err != nil {
				t.Fatal(err)
			}
			retry := f.grant(tc.want, triage.Generation+1)
			requireRetryBrief(t, retry.Brief)
		})
	}
}

// Reject acknowledging an ended retry without applying its result, completing
// triage before settling it, offering a second retry once the first is no
// longer busy, and applying the result again after a restart.
func TestWorkItemTriageRetrySettlesBeforeCompletion(t *testing.T) {
	for _, tc := range []struct {
		name          string
		role          string
		prepare       func(*testing.T) (*fixture, controlplane.LeaseGrant)
		report        func(*fixture, controlplane.LeaseGrant)
		requireEffect func(*fixture, controlplane.LeaseGrant)
		requireNext   func(*fixture, controlplane.LeaseGrant)
	}{
		{
			name: "plan",
			role: planner,
			prepare: func(t *testing.T) (*fixture, controlplane.LeaseGrant) {
				f := setup(t)
				return f, f.triagePlannerStop()
			},
			report: func(f *fixture, retry controlplane.LeaseGrant) {
				reportPlan(f, retry, planText)
			},
			requireEffect: func(f *fixture, retry controlplane.LeaseGrant) {
				f.t.Helper()
				plans := f.storedItem().Plans
				if len(plans) != 1 || plans[0].Generation != retry.Generation || plans[0].Text != planText {
					f.t.Fatalf("stored plans = %+v, want one at generation %d with text %q", plans, retry.Generation, planText)
				}
			},
			requireNext: func(f *fixture, retry controlplane.LeaseGrant) {
				f.t.Helper()
				f.phase(ToImplement)
				author := f.grant(implementer, retry.Generation+1)
				if !strings.Contains(author.Brief, planText) {
					f.t.Fatalf("implementer brief missing plan:\n%s", author.Brief)
				}
			},
		},
		{
			name: "delivery",
			role: implementer,
			prepare: func(t *testing.T) (*fixture, controlplane.LeaseGrant) {
				f := setup(t, "[work]\nreview_rounds = 3\n")
				last := f.reviewStopFixture(true, review.Changes)
				f.pass()
				return f, f.grant(triager, last+1)
			},
			report: func(f *fixture, retry controlplane.LeaseGrant) {
				f.recordDeliveryPush(retry.ID, controlplane.PushMoved)
				f.repo.prs[0].HeadOID = deliveryHead
				f.sync(controlplane.AttemptReport{
					ID:         retry.ID,
					Generation: retry.Generation,
					Result:     harnessResult(f.t, implementerResult(deliverySummary, deliveryRisk)),
				})
			},
			requireEffect: func(f *fixture, _ controlplane.LeaseGrant) {
				f.t.Helper()
				if f.repo.prEdits != 1 || f.repo.prCreates != 0 {
					f.t.Fatalf("pull request writes = %d edits, %d creates, want one edit", f.repo.prEdits, f.repo.prCreates)
				}
				published, pr := f.publishedPR(), f.repo.prs[0]
				if published.PR != 42 || published.Title != deliveryTitle || !strings.Contains(published.Body, deliverySummary) ||
					published.Title != pr.Title || published.Body != pr.Body {
					f.t.Fatalf("published PR = %+v, live PR = %+v, want matching delivery text for PR 42", published, pr)
				}
			},
			requireNext: func(f *fixture, retry controlplane.LeaseGrant) {
				f.t.Helper()
				f.phase(WaitChecks)
				f.noGrant()
				f.requireAttempts(int(retry.Generation))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, triage := tc.prepare(t)
			f.reportTriage(triage, retryDecision)
			f.pass()
			retry := f.grant(tc.role, triage.Generation+1)
			// Report before reconciliation can complete triage on the open grant.
			tc.report(f, retry)
			f.deliveryState(retry.ID, measures.StateEnded, measures.OutcomeDone)
			f.requireTriageCompletion(triage.Generation, false)

			f.restart()
			f.pass()
			f.deliveryState(retry.ID, measures.StateSettled, measures.OutcomeDone)
			tc.requireEffect(f, retry)
			f.requireTriageCompletion(triage.Generation, false)

			f.restart()
			f.pass()
			f.requireTriageCompletion(triage.Generation, true)
			f.noGrant()
			f.requireAttempts(int(retry.Generation))

			f.restart()
			f.pass()
			tc.requireEffect(f, retry)
			f.requireTriageCompletion(triage.Generation, true)
			tc.requireNext(f, retry)
		})
	}
}

const retrySession = "previous-session"

func (f *fixture) triageDesignRetry() controlplane.LeaseGrant {
	f.t.Helper()
	f.planFirst()
	author := f.grant(implementer, 2)
	report := reportStop(f.t, author, "handover", "retry")
	report.Result.Session = retrySession
	f.sync(report)
	f.pass()
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: "head", BaseRef: "main", Author: github.Actor{ID: botAccount}}}
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	last := f.recordReviewVerdict(review.Design, true)
	f.pass()
	triage := f.grant(triager, last+1)
	f.reportTriage(triage, retryDecision)
	f.pass()
	return triage
}

// Reject losing either the guidance or review evidence when a design retry
// resumes a session, and stranding the item if that retry expires.
func TestWorkItemTriageRetryResumesAndSurvivesExpiry(t *testing.T) {
	f := setup(t, ciConfig)
	triage := f.triageDesignRetry()
	retry := f.grant(implementer, triage.Generation+1)
	if retry.Resume != retrySession {
		t.Fatalf("retry session = %q, want %q", retry.Resume, retrySession)
	}
	requireRetryBrief(t, retry.ResumeBrief)
	if !strings.Contains(retry.ResumeBrief, triageOpenDecision) || !strings.Contains(retry.ResumeBrief, "## Failed checks") {
		t.Fatalf("resume brief missing review or check evidence:\n%s", retry.ResumeBrief)
	}
	f.pass()
	f.requireTriageCompletion(triage.Generation, true)
	if expired, err := f.store.ExpireAttempt(t.Context(), retry.ID); err != nil || !expired {
		t.Fatalf("expire retry: %t, %v", expired, err)
	}
	f.pass()
	f.phase(ToFix)
	replacement := f.grant(implementer, retry.Generation+1)
	requireRetryBrief(t, replacement.Brief)
}

// Reject withdrawing and reposting the retry's demand on each pending pass,
// which would keep other runners from taking it when the session wait ends.
func TestWorkItemTriageRetryPreservesSessionWait(t *testing.T) {
	f := setup(t, ciConfig, "[work]\nsession_wait = { other = \"2m\" }\n")
	triage := f.triageDesignRetry()
	syncFallback := func() []controlplane.LeaseGrant {
		t.Helper()
		answer, err := f.leases.Sync(t.Context(), "fallback", controlplane.SyncReport{
			Labels:    []string{"fixture"},
			FreeSlots: map[string]int{"agent": 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		return answer.Granted
	}
	f.now = f.now.Add(time.Minute)
	f.pass()
	if grants := syncFallback(); len(grants) != 0 {
		t.Fatalf("fallback granted before the session wait ended: %+v", grants)
	}
	f.now = f.now.Add(time.Minute)
	f.pass()
	grants := syncFallback()
	if len(grants) != 1 || grants[0].Generation != triage.Generation+1 || grants[0].Role != implementer || grants[0].Resume != "" {
		t.Fatalf("grants = %+v, want one fresh implementer retry", grants)
	}
	requireRetryBrief(t, grants[0].Brief)
}

// Reject reposting retry demand for a foreign PR, an open blocker, or a hold
// discovered by retryTriage's live read. Reject leaving the previously posted
// demand available when stepTriage stops the retry.
func TestWorkItemTriageRetryWithdrawsBehindGate(t *testing.T) {
	for _, gate := range []struct {
		name  string
		apply func(*fixture)
		clear func(*fixture)
	}{
		{
			name:  "foreign PR",
			apply: func(f *fixture) { f.repo.prs[0].Author.ID = botAccount + 1 },
			clear: func(f *fixture) { f.repo.prs[0].Author.ID = botAccount },
		},
		{
			name: "hold",
			apply: func(f *fixture) {
				f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
			},
			clear: func(f *fixture) { f.repo.liveLabels = nil },
		},
		{
			name: "blocked",
			apply: func(f *fixture) {
				f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{issueNumber: {Waiting: true}})
			},
			clear: func(f *fixture) {
				f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), nil)
			},
		},
	} {
		t.Run(gate.name, func(t *testing.T) {
			for _, timing := range []struct {
				name      string
				afterRead bool
			}{
				{name: "before the pass"},
				{name: "during the pass", afterRead: true},
			} {
				t.Run(timing.name, func(t *testing.T) {
					f := setup(t, ciConfig)
					triage := f.triageDesignRetry()
					if timing.afterRead {
						ctx := t.Context()
						row, item := f.phase(ToTriage)
						cfg, commit, _ := f.store.Target()
						facts, err := f.observe(ctx, f.key, item, cfg, false)
						if err != nil {
							t.Fatal(err)
						}
						gate.apply(f)
						if _, err := f.advance(ctx, f.key, row, item, facts, cfg, commit, nil); err != nil {
							t.Fatal(err)
						}
					} else {
						gate.apply(f)
						f.pass()
					}
					f.requireTriageCompletion(triage.Generation, false)

					// Clear the gate without reconciling. Sync while blocked
					// would discard stale demand and hide a missed withdrawal.
					gate.clear(f)
					f.noGrant()
					f.pass()
					f.grant(implementer, triage.Generation+1)
				})
			}
		})
	}
}

// Reject completing before the statement and label are published, completing a
// refusal, or raising either hold again after the maintainer releases it.
func TestWorkItemTriageStopHold(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refused   bool
		statement []string
	}{
		{name: "maintainer", statement: []string{"Fixture access", "The fixture is private.", "Access must be granted.", "Grant fixture access.", maintainerReasons["access"]}},
		{name: "invalid retry", refused: true, statement: []string{"Retry requires guidance", "Leave guidance on the issue", "resumes work without this decision"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			triage := f.triageWorkStop()
			if tc.refused {
				a, err := f.store.Attempt(t.Context(), triage.ID)
				if err != nil {
					t.Fatal(err)
				}
				f.sync(controlplane.AttemptReport{ID: triage.ID, Generation: triage.Generation, Result: harnessResult(t, `{}`)})
				// Insert the invalid stored decision before settling its attempt.
				if err := recordTriageDecision(t.Context(), f.store, issueNumber, triageDecision{
					Generation: triage.Generation,
					Input:      a.Triage,
					Result:     json.RawMessage(strings.Replace(retryDecision, retryGuidance, " ", 1)),
				}); err != nil {
					t.Fatal(err)
				}
				if ok, err := f.store.SettleApplied(t.Context(), triage.ID); err != nil || !ok {
					t.Fatalf("settle triager: %t, %v", ok, err)
				}
				f.pass()
			} else {
				f.reportTriage(triage, maintainerDecision)
			}
			f.pass()
			holds, err := decisions.ListHolds(t.Context(), f.store)
			if err != nil || len(holds) != 1 || holds[0].Phase != "requested" {
				t.Fatalf("requested hold = %+v, error %v", holds, err)
			}
			f.requireTriageCompletion(triage.Generation, false)
			for range 5 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitMaintainer)
			f.requireTriageCompletion(triage.Generation, !tc.refused)
			if len(gh.comments) != 1 || !slices.Equal(gh.labels, []string{"seter" + issues.ActionNeededSuffix}) {
				t.Fatalf("hold publication = %+v, labels = %v", gh.comments, gh.labels)
			}
			for _, want := range tc.statement {
				if !strings.Contains(gh.comments[0].Body, want) {
					t.Errorf("statement missing %q:\n%s", want, gh.comments[0].Body)
				}
			}
			gh.labels = nil
			f.restart()
			for range 4 {
				f.pass()
			}
			f.phase(ToImplement)
			next := f.grant(implementer, triage.Generation+1)
			if strings.Contains(next.Brief, "## Triage guidance") {
				t.Fatalf("ordinary delivery got triage guidance:\n%s", next.Brief)
			}
			f.requireTriageCompletion(triage.Generation, !tc.refused)
			holds, err = decisions.ListHolds(t.Context(), f.store)
			if err != nil || len(holds) != 1 || holds[0].Active() || len(gh.comments) != 1 || len(gh.labels) != 0 {
				t.Fatalf("hold raised again after release: %+v, %v (%v)", holds, gh.labels, err)
			}
			if tc.refused {
				superseded, err := f.store.StepRecorded(t.Context(), f.key, triageStep(triage.Generation)+":superseded")
				if err != nil || !superseded {
					t.Fatalf("refusal superseded = %t, %v", superseded, err)
				}
			}
		})
	}
}
