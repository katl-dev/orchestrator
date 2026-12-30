package control

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject skipping final triage, carrying out one of its ordinary decisions,
// and replacing a maintainer's statement with generic advice.
func TestFinalTriageRaisesOneStatement(t *testing.T) {
	for _, tc := range []struct {
		name, action, category, cause, script string
		spawned                               bool
	}{
		{name: "issue at the generation bound returning retry", action: ledger.TriageRetry, cause: ledger.CauseBudget, spawned: true},
		{name: "spent triage requesting closure", action: ledger.TriageClose, cause: ledger.CauseBudget},
		{name: "failed final triage", script: "exit 1", cause: ledger.CauseBudget, spawned: true},
		{name: "maintainer statement", action: ledger.TriageMaintainer, category: ledger.CategoryInstallation, cause: ledger.CauseTriage},
		{name: "unrecognised category", action: ledger.TriageMaintainer, category: "security", cause: ledger.CauseTriage, spawned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := ledger.Triage{
				Action: tc.action, Reason: "The lease format needs a decision.",
				Summary: "Choose the lease format", Why: "The choice changes a public contract.",
				Do: "Record the format in the issue body.", Category: tc.category,
			}
			f, h := replanFixture(t, []string{marshal(t, decision)}, tc.script)
			f.s.config().Limits.Attempts, f.s.config().Limits.Triages = 1, 1
			f.seedReplan("", decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeNoProgress))
			if tc.spawned {
				marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: 9, Key: "lease-format", Generation: decide.MaxTriageGeneration})
				if err != nil {
					t.Fatal(err)
				}
				f.edit(func(st *githubtest.State) { st.Issue.Body += "\n\n" + marker })
			} else {
				f.seed(func(d *issue.Document) {
					d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.DoneRow(config.RoleTriager),
						decidetest.KindlingRow(ledger.OutcomeRefused, decidetest.WithDetail("the named blocker closed")))
				})
			}

			f.replanStep(decide.ActTriage)
			f.replanStep(decide.ActEscalate)
			f.replanStep(decide.ActNone)
			l := f.document().Ledger
			assertHeld(t, f)
			if len(h.specs) != 1 || l.SpentAttempts(config.RoleImplementer) != 1 ||
				len(f.statements()) != 1 {
				t.Fatalf("calls %d, ledger %q, statements %q, labels %q", len(h.specs), f.outcomes(), f.statements(), f.labels())
			}
			reason, other := "spent its ordinary triage allowance", "ends a chain of issues that triage filed"
			if tc.spawned {
				reason, other = other, reason
			}
			briefHas(t, h.specs[0].Brief, []string{reason, "Return `existing`", "return `maintainer`"}, []string{other, "retry", "close_issue"})
			st := l.Last().Statement
			if st == nil || st.Cause != tc.cause {
				t.Fatalf("statement = %+v, want cause %q", st, tc.cause)
			}
			if tc.action == ledger.TriageMaintainer {
				wantCategory := tc.category
				if wantCategory == "security" {
					wantCategory = ""
				}
				if st.Summary != decision.Summary || st.Why != decision.Why || st.Do != decision.Do ||
					st.Blocks != decision.Reason || st.Category != wantCategory {
					t.Errorf("statement = %+v, want the triager's fields and category %q", st, wantCategory)
				}
			} else {
				want := "The final triage returned " + tc.action
				if tc.script != "" {
					want = "The final triage did not finish"
				}
				briefHas(t, f.statements()[0], []string{"1 implementer attempts", want}, nil)
			}
			if slices.ContainsFunc(l.Attempts, func(a ledger.Attempt) bool { return a.Outcome == ledger.OutcomeDeferred }) {
				t.Errorf("a final triage granted another attempt: %s", f.outcomes())
			}
		})
	}
}

// Reject losing the need after a refusal, looking back only one entry,
// omitting it from final triage, or showing it twice for a plain stop.
func TestTriageBriefKeepsOriginalNeed(t *testing.T) {
	for _, tc := range []struct {
		name, refusal string
		limit         int
		decision      bool
	}{
		{name: "link refusal", refusal: "#9 does not exist", limit: 2},
		{name: "link refusal in final triage", refusal: "#9 does not exist", limit: 1},
		{name: "refused triage decision", refusal: "#9 is not an open issue", limit: 2, decision: true},
		{name: "plain stop", limit: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replanFixture(t, []string{marshal(t, ledger.Triage{Action: ledger.TriageMaintainer})})
			f.s.config().Limits.Triages = tc.limit
			need := ledger.Need{
				Kind: ledger.NeedPrerequisite, Summary: "Expiry support is missing.",
				What: "The lease parser rejects the expiry field.",
				Why:  "The parser lives in a separate package outside this issue's scope.",
			}
			if tc.refusal != "" && !tc.decision {
				need.Issue = 9
			}
			f.seedReplan("", decidetest.StoppedRow(config.RoleImplementer, need, decidetest.WithDetail("")))
			if tc.refusal != "" {
				f.seed(func(d *issue.Document) {
					if tc.decision {
						d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.TriageRow(ledger.Triage{Action: ledger.TriageExisting, Issue: 9}))
					} else {
						// An earlier retry spent one triage before the current stop.
						d.Ledger.Attempts = slices.Insert(d.Ledger.Attempts, 0, decidetest.TriageRow(ledger.Triage{Action: ledger.TriageRetry}))
					}
					d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.KindlingRow(ledger.OutcomeRefused, decidetest.WithDetail(tc.refusal)))
				})
			}

			f.replanStep(decide.ActTriage)
			if len(h.specs) != 1 {
				t.Fatalf("launched %d attempts, want one triage", len(h.specs))
			}
			brief := h.specs[0].Brief
			const needHeading = "**Need.** prerequisite"
			present := []string{needHeading, need.What, need.Why}
			if tc.refusal != "" {
				present = append(present, tc.refusal)
			}
			const finalAllowance = "This issue has spent its ordinary triage allowance."
			var absent []string
			if tc.limit == 1 {
				present = append(present, finalAllowance, "Return `existing`", "return `maintainer`")
			} else {
				absent = append(absent, finalAllowance)
			}
			briefHas(t, brief, present, absent)
			if strings.Count(brief, needHeading) > 1 {
				t.Errorf("brief repeats the need:\n%s", brief)
			}
		})
	}
}

// Triage needs the check failure and the post-release ledger in chronological
// order. The earlier allowance must not reappear as history.
func TestTriageBriefOrdersEvidence(t *testing.T) {
	f, h := replanFixture(t, []string{marshal(t, ledger.Triage{Action: ledger.TriageMaintainer})})
	start := time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC)
	// The history limit must leave a valid line when trimming Unicode text.
	padding := strings.Repeat("x", 159-len("lease is missing its expiry "))
	f.seedReplan(ledger.OutcomeDesign, decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Expiry support is missing.", What: "The lease has no expiry."}, decidetest.WithDetail("lease is missing\nits expiry "+padding+"é!"), decidetest.WithStarted(start), decidetest.WithProfile("two/c/low")))
	const plannerProfile = "two/d/low"
	f.seed(func(d *issue.Document) {
		for i := range d.Ledger.Attempts {
			if d.Ledger.Attempts[i].Role == config.RolePlanner {
				d.Ledger.Attempts[i].Profile = plannerProfile
			}
		}
		d.Ledger.Attempts = append([]ledger.Attempt{
			decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeChecksFailed, decidetest.WithDetail("obsolete diagnostic")),
			decidetest.KindlingRow(ledger.OutcomeReleased),
		}, d.Ledger.Attempts...)
	})
	f.add(github.Issue{Number: 9, Title: "Lease expiry follow-up"})
	dir := f.s.ws.IssueDir(7)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "last-check.md"), []byte("Check failed: lease expiry is absent.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.replanStep(decide.ActTriage)
	brief := h.specs[0].Brief
	previous := -1
	for _, section := range []string{
		"# Issue #7", "## Why it stopped", "## Last check report\n\nCheck failed: lease expiry is absent.",
		"## Latest review", priorPlanText, "## History", "planner `" + plannerProfile + "` done:",
		"- 2026-12-08 10:30 UTC implementer `two/c/low` stopped: lease is missing its expiry " + padding + "…\n",
		"Open pull request #70", "## Allowed actions", "## Other open issues\n\n- #9: Lease expiry follow-up",
	} {
		index := strings.Index(brief, section)
		if index <= previous {
			t.Fatalf("missing or misplaced %q in brief:\n%s", section, brief)
		}
		previous = index
	}
	briefHas(t, brief, nil, []string{"obsolete diagnostic"})
}

// The next author receives the triager's reason and guidance before the plan.
// Once the author has acted, the guidance no longer applies to a later run.
func TestRetryGuidanceReachesNextAuthor(t *testing.T) {
	decision := ledger.Triage{Action: ledger.TriageRetry, Reason: "Expiry is now supported.", Guidance: "Use the existing expiry field."}
	f, h := replanFixture(t, []string{marshal(t, decision), replanDelivery}, "", "printf delivered > lease.txt")
	f.seedReplan("", decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Expiry support is missing."}))
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	f.replanStep(decide.ActImplement)
	brief := h.specs[1].Brief
	guidance := "## Triage guidance\n\n" + decision.Reason + "\n\n" + decision.Guidance
	if i, j := strings.Index(brief, guidance), strings.Index(brief, priorPlanText); i < 0 || j <= i {
		t.Fatalf("guidance must precede the plan:\n%s", brief)
	}
	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	later, err := briefsFor(f.s).ImplementBrief(ctx, o.Snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	briefHas(t, later, nil, []string{"## Triage guidance"})
}

// A resolver that gives up must leave the deferral guidance for the author.
func TestRetryGuidanceReachesAuthorResolvingConflict(t *testing.T) {
	decision := ledger.Triage{Action: ledger.TriageRetry, Reason: "Expiry is now supported.", Guidance: "Use the existing expiry field."}
	f, h := replanFixture(t, []string{marshal(t, decision), `{"status":"stopped","need":{"kind":"design","summary":"Choose how to combine the changes","what":"Both sides changed the lease format.","why":"The formats cannot both apply."}}`, replanDelivery},
		"", "", "printf 'merged lease\n' > old-pr.txt")
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.seedReplan(ledger.OutcomeApprove, decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Expiry support is missing."}))
	f.repo.Commit("main", map[string]string{"old-pr.txt": "default branch\n"}, "change the same file")
	f.edit(func(st *githubtest.State) {
		st.PR.Mergeable = new(bool)
		st.PR.MergeableState = "dirty"
	})

	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	f.replanStep(decide.ActRebase)
	if next := f.next(); next.Kind != decide.ActRebase || !next.Escalated {
		t.Fatalf("resolver did not hand the conflict to the author: %+v", next)
	}
	f.replanStep(decide.ActRebase)
	if len(h.specs) < 3 {
		t.Fatalf("author did not receive a brief: %s", f.outcomes())
	}
	briefHas(t, h.specs[2].Brief, []string{"/launch/pr.patch", "## Triage guidance", decision.Reason, decision.Guidance}, nil)
}

// TestAcceptTriageRevisesTheWork accepts #134.
//
// “with the fake harness and fake tracker, an issue whose plan no longer fits
// is triaged into a redone plan, and its pull request is kept or closed as
// triage decides. An issue that no longer makes sense is closed only after
// each of its requirements is met, dropped by a recorded decision, or carried
// by a named open issue. Neither needs the maintainer. This is shown by a test
// that `scripts/check` runs.”
func TestAcceptTriageRevisesTheWork(t *testing.T) {
	for _, tc := range []struct {
		name         string
		disposition  string
		authorScript string
	}{
		{"redo/keep", ledger.PrKeep, "test -e old-pr.txt\nprintf replacement > replacement.txt"},
		{"redo/close", ledger.PrClose, "test ! -e old-pr.txt\nprintf replacement > replacement.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replanFixture(t, []string{
				triageResult(t, ledger.TriageRedo, tc.disposition), planResult(t), replanDelivery, jobstest.ReviewResultJSON(ledger.OutcomeApprove),
			}, "", "", tc.authorScript)
			f.seedReplan(ledger.OutcomeDesign, decidetest.AttemptRow(""))

			f.replanStep(decide.ActTriage)
			f.replanStep(decide.ActUnblock)
			if tc.disposition == ledger.PrClose {
				// The tracker holds only the latest PR once delivery opens a new one.
				st := f.state()
				if st.PR == nil || st.PR.Number != 70 || st.PR.State != "closed" ||
					f.writes("PATCH pulls/70") != 1 || len(f.commentsOn(70, replanReason)) != 1 || branchPushed(f) {
					t.Fatalf("redo did not close PR #70 once with its reason and delete its branch: PR %+v, writes %v", st.PR, st.Writes)
				}
			}
			f.replanStep(decide.ActPlan)
			f.replanStep(decide.ActImplement)
			f.replanStep(decide.ActReview)
			if next := f.next(); next.Kind != decide.ActMerge {
				t.Errorf("approved replacement leads to %s (%s), want merge", next.Kind, next.Reason)
			}

			if len(h.specs) != 4 {
				t.Fatalf("got %d model calls, want triage, plan, delivery and finder: %s", len(h.specs), f.outcomes())
			}
			briefHas(t, h.specs[1].Brief, []string{replanReason, scopeChange, "queue expires leases"}, []string{priorPlanText})
			briefHas(t, h.specs[2].Brief, []string{newPlanText}, []string{priorPlanText, priorReviewText})
			briefHas(t, h.specs[3].Brief, []string{newPlanText, "full review"}, []string{priorReviewText, "Earlier review"})

			st := f.state()
			if st.PR == nil || st.PR.State != "open" {
				t.Fatalf("replacement delivery has no open PR: %+v", st.PR)
			}
			if tc.disposition == ledger.PrKeep && (st.PR.Number != 70 || f.writes("POST pulls") != 0) {
				t.Errorf("redo replaced the kept PR: got #%d, writes %v", st.PR.Number, st.Writes)
			}
			if tc.disposition == ledger.PrClose && (st.PR.Number == 70 || f.writes("POST pulls") != 1) {
				t.Errorf("redo did not deliver a new PR after closing #70: got #%d, writes %v", st.PR.Number, st.Writes)
			}
			wantBody := strings.TrimSpace(replanDecision(ledger.TriageRedo, tc.disposition).ReplacementBody)
			if st.Issue.Body != wantBody {
				t.Errorf("issue #7 body = %q, want %q", st.Issue.Body, wantBody)
			}
			assertNotHeld(t, f)
		})
	}

	for _, tc := range []struct {
		name     string
		evidence string
	}{
		{"close/every disposition", "Decision on #50: backoff is no longer reported."},
		{"close/uncovered requirement stays open", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const backoffRequirement = "Reports retry backoff."
			result := moveQueueRequirements()
			result.Account = append(result.Account, issue.RequirementDisposition{
				Quote: backoffRequirement, Disposition: "dropped", Evidence: tc.evidence,
			})
			var again []string
			if tc.evidence == "" {
				again = []string{marshal(t, result), marshal(t, result), marshal(t, result)}
			}
			f, h := closureFixture(t, result, true, again...)
			f.add(github.Issue{Number: 8, Title: "Open prerequisite"})
			f.add(github.Issue{Number: 40, Title: "Waits on reports"})
			f.add(github.Issue{Number: 50, State: "closed", Title: "Drop retry backoff reporting", Body: "Backoff is no longer reported."})
			f.edit(func(st *githubtest.State) {
				st.Issue.Body = closureSource + "\n- " + backoffRequirement
				st.Edges = map[int][]int{7: {8}, 40: {7}}
			})

			f.replanStep(decide.ActTriage)
			f.replanStep(decide.ActAssessClosure)
			before := f.state()
			if before.Issue.State != "open" || slices.ContainsFunc(before.Writes, func(write string) bool {
				return write == "PATCH issues/30" || write == "POST issues" || strings.HasSuffix(write, "/dependencies/blocked_by")
			}) {
				t.Fatalf("closure assessment changed the source state or transferred requirements: %v", before.Writes)
			}
			runs := 2
			if tc.evidence == "" {
				// A drop with no decision is no usable answer: repaired, then asked again.
				f.replanStep(decide.ActAssessClosure)
				f.replanStep(decide.ActEscalate)
				runs = 5
			} else {
				f.replanStep(decide.ActApplyClosure)
			}

			if len(h.specs) != runs {
				t.Errorf("got %d model calls, want only triage and closure assessment: %s", len(h.specs), f.outcomes())
			}
			st := f.state()
			destination, _ := st.Find(30)
			created := f.created()
			closing := f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))
			if tc.evidence == "" {
				assertHeld(t, f)
				if st.Issue.State != "open" ||
					destination.Body != closureDestination || len(created) != 0 || len(closing) != 0 ||
					st.PR == nil || st.PR.Number != 70 || st.PR.State != "open" || !branchPushed(f) {
					t.Fatalf("a drop without a decision must preserve the work and ask the maintainer: issue %+v, writes %v", st.Issue, st.Writes)
				}
				return
			}

			if destination.State != "open" || destination.Body != closureIntegrated {
				t.Errorf("destination did not carry the moved requirements: %+v", destination)
			}
			if len(created) != 1 || created[0].State != "open" || !strings.Contains(created[0].Body, "Reports retries.") {
				t.Fatalf("want one open issue carrying the retry requirement, got %+v", created)
			}
			draftNumber := created[0].Number
			if !slices.Equal(st.Edges[30], []int{8}) || !slices.Equal(st.Edges[draftNumber], []int{8}) ||
				!slices.Equal(st.Edges[40], []int{7, 30, draftNumber}) {
				t.Errorf("closure lost a prerequisite or dependant: %v", st.Edges)
			}
			if st.Issue.State != "closed" || st.Issue.StateReason != "not_planned" ||
				f.writes("PATCH issues/30") != 1 || f.writes("POST issues") != 1 ||
				len(st.Writes) == 0 || st.Writes[len(st.Writes)-1] != "PATCH issues/7" {
				t.Errorf("source did not close as not planned after the transfers: issue %+v, writes %v", st.Issue, st.Writes)
			}
			if st.PR == nil || st.PR.Number != 70 || st.PR.State != "closed" || branchPushed(f) {
				t.Errorf("closure did not dispose of PR #70 and its branch: PR %+v, writes %v", st.PR, st.Writes)
			}
			if len(closing) != 1 || !strings.Contains(closing[0], "Decision on #50") {
				t.Errorf("want one closing comment citing the decision on #50, got %q", closing)
			}
			assertNotHeld(t, f)
		})
	}
}
