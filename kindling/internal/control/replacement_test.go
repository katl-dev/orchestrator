package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

var replacementOutcomes = []string{
	"A rejected lease carries a stable error.",
	"The status endpoint reports active leases.",
	"Workers renew leases before the deadline.",
	"The scheduler assigns released capacity.",
	"The store retains revision history.",
	"Expired leases move to the recovery queue.",
	"A summary lists all completed deliveries.",
}

func replacementFixture(t *testing.T, revise func(*ledger.Triage), setup func(*fixture)) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := diagnosisFixture(t, "", "")
	f.s.config().Limits = decidetest.SpendLimits()
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Limits.AttemptTimeout.Duration = time.Minute
	head := f.seedReplan(ledger.OutcomeDesign, decidetest.AttemptRow(""))
	scriptReviewedCeilingScope(f, h, head)
	var findingID string
	f.seed(func(d *issue.Document) {
		d.Ledger.Attempts[0].Cost = 6
		d.EditPR(70, func(p *issue.PullRequestRecords) {
			r := &p.Reviews[len(p.Reviews)-1].Value
			r.CheckerStarted = r.Started.Add(time.Second)
			findingID = r.ScopeFindingID(r.Findings[0])
		})
	})
	answer := ledger.Triage{Action: ledger.TriageReplace, Reason: "These checked outcomes can ship in order.", PRDisposition: ledger.PrClose, Defect: issue.DefectNone, ReplacementAnswer: &ledger.ReplacementAnswer{}}
	answer.Requirements = []ledger.ReplacementRequirementAnswer{}
	answer.Findings = []ledger.ReplacementFindingAnswer{{FindingID: findingID, PartKey: "part-1", Case: "Reject a malformed lease before expiry can read it."}}
	var body strings.Builder
	body.WriteString("Deliver lease processing in stages.\n\n**Done when:**\n\n")
	for k, outcome := range replacementOutcomes {
		key := fmt.Sprintf("part-%d", k+1)
		fmt.Fprintf(&body, "- %s\n", outcome)
		answer.Parts = append(answer.Parts, ledger.ReplacementPartAnswer{
			Key:     key,
			Outcome: outcome,
			Design:  "docs/design/issues.md",
			Draft: ledger.ReplacementDraftAnswer{
				Kind:   issue.DraftTask,
				Title:  fmt.Sprintf("Deliver lease outcome %d", k+1),
				Body:   "Deliver this lease outcome.\n\n**Done when:** " + outcome + "\n\n**Design:** docs/design/issues.md",
				Defect: issue.DefectNone,
			},
		})
		answer.Criteria = append(answer.Criteria, ledger.ReplacementCriterionAnswer{Item: k + 1, Quote: outcome, PartKey: key})
	}
	if revise != nil {
		revise(&answer)
	}
	h.results[1] = marshal(t, struct {
		ledger.Triage
		FirstOnly any `json:"first_only"`
	}{Triage: answer})
	f.edit(func(st *githubtest.State) {
		st.Issue.Body, st.Issue.ID = body.String(), 7000
		st.PR.Base.Ref = "main"
		st.Add(github.Issue{Number: 70, PullRequest: &github.IssuePR{}, User: github.User{Login: "me"}})
		st.ListIssues = true
		st.Edges = map[int][]int{}
	})
	if setup != nil {
		setup(f)
	}
	f.replanStep(decide.ActDiagnose)
	f.replanStep(decide.ActTriage)
	return f, h
}

// Crash after the first outstanding write on each pass. A transfer that
// unlinks first, forgets a removed edge, or buys another grant cannot pass.
func TestReviewedReplacementReplay(t *testing.T) {
	f, h := replacementFixture(t, nil, func(f *fixture) {
		f.edit(func(st *githubtest.State) {
			for n := 200; n < 218; n++ {
				st.Add(github.Issue{Number: n, Title: fmt.Sprintf("Dependant %d", n)})
				st.Edges[n] = []int{7}
			}
		})
	})
	if decision := f.lastAttempt(config.RoleTriager); decision.Triage == nil || decision.Triage.Action != ledger.TriageReplace {
		t.Fatalf("replacement choice not recorded: %+v, brief %s", decision, h.specs[1].Brief)
	}
	briefHas(t, h.specs[1].Brief, []string{"diff.patch", replacementOutcomes[6], priorPlanText, "final disposition block"}, nil)
	if h.specs[1].Web {
		t.Fatal("restricted triage had web access")
	}
	f.edit(func(st *githubtest.State) {
		st.Add(github.Issue{Number: 81, Title: "Blocker"})
		st.Edges[7] = []int{81}
	})
	charged := f.document().Ledger.TotalSpend()
	sawClosedCrash := false
	sawLastUnlinkCrash := false
	lateDependant := 218
	for pass := 0; ; pass++ {
		if pass == 100 {
			t.Fatal("replacement failed to settle")
		}
		f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = len(st.Writes)+1, true })
		err := f.reconcile()
		b := f.document().ReplacementBatch
		st := f.state()
		var unlinked int
		for n := 200; n < 218; n++ {
			if slices.Contains(st.Edges[n], 7) {
				continue
			}
			unlinked++
			if !slices.Contains(st.Edges[n], 106) {
				t.Fatalf("dependant #%d has no verified wait after pass %d: %v", n, pass, st.Edges[n])
			}
			doc, err := f.s.store.Load(n)
			if err != nil || !slices.Contains(doc.Ledger.DeliveryWaits, ledger.DeliveryWait{Blocker: 106, CompletedOnly: true}) {
				t.Fatalf("dependant #%d lost its recorded wait: %+v, %v", n, doc.Ledger.DeliveryWaits, err)
			}
		}
		if b != nil && b.Done {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		if err == nil {
			t.Fatalf("pass %d neither completed nor observed the lost write: %v", pass, st.Writes)
		}
		sawClosedCrash = sawClosedCrash || st.Issue.State == "closed"
		if !sawLastUnlinkCrash && unlinked == 18 && st.Issue.State == "open" {
			sawLastUnlinkCrash = true
			f.edit(func(st *githubtest.State) {
				st.Add(github.Issue{Number: lateDependant, Title: "New dependant while closure is pending"})
				st.Edges[lateDependant] = []int{7, 81}
			})
		}
		f.restartReplan()
		if (unlinked == 18 || st.PR.State == "closed") && !f.resyncReplanScheduled() {
			t.Fatal("resync forgot the pending replacement after external effects")
		}
	}
	st := f.state()
	if !sawClosedCrash || !sawLastUnlinkCrash || st.Issue.StateReason != "not_planned" ||
		st.PR.State != "closed" || branchPushed(f) || len(f.document().ReplacementBatch.Verified) != 7 || len(h.specs) != 2 || charged != f.document().Ledger.TotalSpend() {
		t.Fatalf("incorrect completion: closed crash %v, unlink crash %v, state %s, parts %d, grants %d, charged %f",
			sawClosedCrash, sawLastUnlinkCrash, st.Issue.StateReason, len(f.document().ReplacementBatch.Verified), len(h.specs), f.document().Ledger.TotalSpend())
	}
	if !slices.Equal(st.Edges[lateDependant], []int{81, 106}) {
		t.Fatalf("late dependant lost an unrelated wait or missed the replacement: %v", st.Edges[lateDependant])
	}
	if !slices.Contains(st.Edges[100], 81) {
		t.Fatal("the first task did not inherit the source blocker")
	}
	for k, number := range f.document().ReplacementBatch.Verified {
		if k > 0 && !slices.Contains(st.Edges[number], number-1) {
			t.Fatalf("part #%d does not wait for its predecessor", number)
		}
		o, err := f.s.reader.Read(t.Context(), number)
		if err != nil || o.ReadablePlan() || o.Spend.Total != 0 || !o.NeedsPlannerRun() {
			t.Fatalf("part #%d did not get a fresh planned assignment and budget: %v", number, err)
		}
	}
	f.edit(func(st *githubtest.State) { delete(st.Edges, 200) })
	waiter, err := f.s.reader.Read(t.Context(), 200)
	if err != nil || !slices.Contains(waiter.BlockedBy, 106) {
		t.Fatalf("the recorded wait did not cover a stale dependency read: %v, %v", waiter.BlockedBy, err)
	}

	var accounts int
	for _, c := range st.Comments[7] {
		if strings.Contains(c.Body, "after reviewed replacement") {
			accounts++
			for k := range replacementOutcomes {
				if !strings.Contains(c.Body, fmt.Sprintf("%d. #%d", k+1, k+100)) {
					t.Fatalf("closing account misses part %d: %s", k+1, c.Body)
				}
			}
		}
	}
	if accounts != 1 {
		t.Fatalf("got %d accounts", accounts)
	}
}

func TestReviewedReplacementRefusesUncoveredAndKeptDelivery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revise func(*ledger.Triage)
	}{
		{"coverage", func(a *ledger.Triage) { a.Criteria = a.Criteria[:6] }},
		{"checked finding", func(a *ledger.Triage) { a.Findings = []ledger.ReplacementFindingAnswer{} }},
		{"keep", func(a *ledger.Triage) { a.PRDisposition = ledger.PrKeep }},
		{"extra work", func(a *ledger.Triage) { a.BlockedBy = []int{81} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := replacementFixture(t, tc.revise, nil)
			if last := f.lastAttempt(config.RoleTriager); last.Outcome != ledger.OutcomeFailed || last.Triage != nil {
				t.Fatalf("rejected answer recorded as applicable: %+v", last)
			}
			f.replanStep(decide.ActEscalate)
			if len(f.created()) != 0 || f.state().PR.State != "open" || !branchPushed(f) {
				t.Fatalf("an invalid account changed delivery: %v", f.state().Writes)
			}
		})
	}
}

func TestReviewedReplacementOfferRequiresAvailableEvidenceAndUnusedAllowance(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(*fixture)
		split bool
	}{
		{
			"withheld PR",
			func(f *fixture) {
				f.edit(func(st *githubtest.State) { st.Update(70, func(i *github.Issue) { i.User.Login = "outsider" }) })
			},
			true,
		},
		{
			"spent depth",
			func(f *fixture) {
				marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: 2, Key: "previous-part", Generation: 1, SplitDepth: 2})
				if err != nil {
					t.Fatal(err)
				}
				f.edit(func(st *githubtest.State) { st.Issue.Body += "\n\n" + marker })
			},
			false,
		},
		{
			"earlier offer",
			func(f *fixture) {
				f.seed(func(d *issue.Document) {
					old := ledger.Attempt{
						Role:         config.RoleTriager,
						Started:      time.Now().Add(-time.Hour),
						Purpose:      ledger.PurposeCeilingTriage,
						Outcome:      ledger.OutcomeDone,
						TriageTarget: &ledger.TriageTarget{ReviewReplacement: &ledger.ReplacementOffer{}},
					}
					release := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReleased, Started: old.Started.Add(time.Minute)}
					d.Ledger.Attempts = append([]ledger.Attempt{old, release}, d.Ledger.Attempts...)
				})
			},
			true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replacementFixture(t, nil, tc.set)
			schema := string(h.specs[1].ResultSchema)
			if strings.Contains(schema, `"replace"`) || strings.Contains(schema, `"split"`) != tc.split ||
				f.lastAttempt(config.RoleTriager).Triage != nil || f.document().ReplacementBatch != nil {
				t.Fatalf("invalid offer, schema %s, outcome %s", schema, f.outcomes())
			}
		})
	}
}

func TestReviewedReplacementRevalidatesPullRequestBeforeDisposal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fixture)
		want   decide.ActionKind
	}{
		{
			"changed head",
			func(f *fixture) {
				head := f.repo.Commit(issue.BranchName(7), map[string]string{"new.txt": "different head\n"}, "change head")
				f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
			},
			decide.ActApplyReplacement,
		},
		{
			"stacked head",
			func(f *fixture) {
				f.edit(func(st *githubtest.State) {
					stacked := githubtest.OpenPR(st.PR.Head.SHA, false)
					stacked.Number, stacked.Base.Ref = 71, issue.BranchName(7)
					st.OtherPRs = append(st.OtherPRs, *stacked)
				})
			},
			decide.ActApplyReplacement,
		},
		{
			"merge won",
			func(f *fixture) {
				f.edit(func(st *githubtest.State) { st.PR.Merged, st.PR.State = true, "closed" })
			},
			decide.ActFileDrafts,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := replacementFixture(t, nil, nil)
			tc.change(f)
			if got := f.next(); got.Kind != tc.want {
				t.Fatalf("next after PR changed: %+v", got)
			}
			if tc.want == decide.ActApplyReplacement {
				f.must()
			}
			if f.document().ReplacementBatch != nil || slices.Contains(f.state().Writes, "PATCH pulls/70") || !branchPushed(f) {
				t.Fatalf("stale answer applied a disposition: %v", f.state().Writes)
			}
		})
	}
}

func TestReviewedReplacementHoldsAConflictingPartialTransfer(t *testing.T) {
	f, h := replacementFixture(t, nil, func(f *fixture) {
		f.edit(func(st *githubtest.State) {
			for n := 90; n <= 91; n++ {
				st.Add(github.Issue{Number: n, Title: fmt.Sprintf("Dependant %d", n)})
				st.Edges[n] = []int{7}
			}
			st.FailOn, st.Lost = "DELETE issues/90/dependencies/blocked_by/7000", true
		})
	})
	if err := f.reconcile(); err == nil {
		t.Fatalf("expected lost response from the first unlink: writes %v, next %+v, failOn %q, hold %s", f.state().Writes, f.next(), f.state().FailOn, f.statements())
	}
	f.edit(func(st *githubtest.State) { delete(st.Edges, 90) })
	f.restartReplan()
	f.replanStep(decide.ActApplyReplacement)
	assertHeld(t, f)
	if b := f.document().ReplacementBatch; !b.Pending() || len(f.created()) != 7 ||
		!slices.Contains(f.state().Edges[91], 7) || len(h.specs) != 2 {
		t.Fatalf("partial transfer lost its fence or removed a remaining wait: %v", f.state().Edges)
	}
	f.edit(func(st *githubtest.State) {
		st.Edges[90] = []int{106}
		st.Issue.Labels = slices.DeleteFunc(st.Issue.Labels, func(label github.Label) bool { return label.Name == issue.LabelActionNeeded })
	})
	f.replanStep(decide.ActRelease)
	f.replanStep(decide.ActApplyReplacement)
	if b := f.document().ReplacementBatch; !b.Done || len(f.created()) != 7 || len(h.specs) != 2 {
		t.Fatal("release did not finish the original replacement")
	}
}

// A local reservation is reversible if a merge wins before PR disposal.
func TestReviewedReplacementMergeSupersedesAnUnstartedBatch(t *testing.T) {
	f, _ := replacementFixture(t, nil, nil)
	a := f.lastAttempt(config.RoleTriager)
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	drafts, err := answers.ReviewedReplacement(o.Snapshot, &a)
	if err != nil {
		t.Fatal(err)
	}
	err = f.s.filer.ReserveReplacement(t.Context(), filing.Replacement{
		Grant:     a.Started,
		Action:    issues.FileReviewedReplacementPart,
		Source:    o.Issue,
		PR:        o.PR,
		Parts:     drafts,
		Allowance: a.TriageTarget.ReviewReplacement.Allowance,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.edit(func(st *githubtest.State) { st.PR.State, st.PR.Merged = "closed", true })
	f.restartReplan()
	f.replanStep(decide.ActApplyReplacement)
	membership, err := f.s.store.Membership()
	if err != nil || membership.Homes[7] || f.document().ReplacementBatch != nil || len(f.created()) != 0 ||
		f.next().Kind != decide.ActFileDrafts || !branchPushed(f) {
		t.Fatalf("the unstarted replacement did not give way to the merge: %+v, %v", membership, err)
	}
}
