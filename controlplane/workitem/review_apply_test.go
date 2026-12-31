package workitem

import (
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

const refutedDefect = `{"finding":"1","holds":"no","reason":"The caller accepts empty input.","origin":null,"trigger":null,"consequence":null,"confirmed":null,"duplicate":null,"group":null}`

const (
	cosmeticFinding = `{"question":"defect","at":{"path":"main.go","line":2},"origin":"change","trigger":"ordinary","consequence":"cosmetic","effect":"The name is unclear.","on_main":"The name describes its purpose.","elsewhere":[],"evidence":"The temporary name hides its purpose.","edit":null,"title":"Clarify the temporary name","done_when":"The name describes its purpose.","carries":null}`
	confirmedNit    = `{"finding":"1","holds":"yes","reason":"The name is unclear.","origin":"change","trigger":"ordinary","consequence":"cosmetic","confirmed":[],"duplicate":null,"group":null}`
	foundNit        = `{"summary":"Found unclear wording.","findings":[` + cosmeticFinding + `],"open_decision":null}`
)

func (f *reviewFixture) beginRound(generation int64, result string) (controlplane.LeaseGrant, controlplane.LeaseGrant) {
	f.t.Helper()
	f.reviewPass()
	role := reviewer
	if slices.Contains(f.repo.prs[0].Labels, "risk/change") {
		role = riskyReviewer
	}
	g := f.grant(role, generation)
	f.endReview(g, result)
	f.reviewPass()
	return g, f.grant(checker, generation+1)
}

func (f *reviewFixture) recordedRounds() []Review {
	f.t.Helper()
	rounds, err := itemReviews(f.t.Context(), f.store, f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	slices.SortFunc(rounds, func(a, b Review) int { return cmp.Compare(a.Generation, b.Generation) })
	return rounds
}

// A checker that confirms an ordinary defect must block from the verified
// facts, and the GitHub check must point to the round that blocked.
func TestReviewAppliesConfirmedBlock(t *testing.T) {
	f := setupReview(t)
	g, c := f.beginRound(1, foundDefect)
	f.endReview(c, confirmedBlock())
	f.reviewPass()
	f.pass()
	f.phase(ToFix)
	for range 2 {
		f.reviewPass()
	}
	rounds := f.recordedRounds()
	if len(rounds) != 1 || rounds[0].Verdict != review.Changes || rounds[0].Reviewer != g.ID ||
		rounds[0].Checker != c.ID || !rounds[0].Concluded {
		t.Fatalf("recorded rounds = %+v", rounds)
	}
	if posts := f.repo.reviewPosts; len(posts) != 1 || posts[0].Verdict != review.Changes ||
		posts[0].Findings[0].Disposition != review.Block || posts[0].Findings[0].Trigger.Value() != "ordinary" {
		t.Fatalf("review posts = %+v", posts)
	}
	if checks := f.repo.reviewChecks; len(checks) != 1 || checks[0].Conclusion != "failure" ||
		!strings.Contains(checks[0].Summary, f.repo.ReviewHTMLURL(42, 1)) {
		t.Fatalf("concluded checks = %+v", checks)
	}
}

// Recording only the verified fields or only one disposition loses the
// correction. Locations must retain their paths and lines through storage.
func TestReviewRecordsFindingCorrections(t *testing.T) {
	noElsewhere := strings.Replace(foundDefect, `[{"path":"main.go","line":3},{"path":"runner.go","line":1}]`, "[]", 1)
	for _, tc := range []struct {
		name, found, checks                     string
		reported, checked                       review.Trigger
		reportedDisposition, checkedDisposition review.Disposition
		elsewhere, confirmed                    []resultSite
	}{
		{
			name:                "overturned block",
			found:               strings.Replace(noElsewhere, `"operator"`, `"ordinary"`, 1),
			checks:              strings.Replace(confirmedBlock(), `"ordinary"`, `"operator"`, 1),
			reported:            review.Ordinary,
			checked:             review.Operator,
			reportedDisposition: review.Block,
			checkedDisposition:  review.FollowUp,
			elsewhere:           []resultSite{},
			confirmed:           []resultSite{},
		},
		{
			name:                "promoted follow-up",
			found:               noElsewhere,
			checks:              confirmedBlock(),
			reported:            review.Operator,
			checked:             review.Ordinary,
			reportedDisposition: review.FollowUp,
			checkedDisposition:  review.Block,
			elsewhere:           []resultSite{},
			confirmed:           []resultSite{},
		},
		{
			name:                "corrected sites",
			found:               foundDefect,
			checks:              confirmedDefect,
			reported:            review.Operator,
			checked:             review.Ordinary,
			reportedDisposition: review.ArchitectureFollowUp,
			checkedDisposition:  review.ArchitectureFollowUp,
			elsewhere:           []resultSite{{Path: "main.go", Line: 3}, {Path: "runner.go", Line: 1}},
			confirmed:           []resultSite{{Path: "main.go", Line: 3}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupReview(t)
			_, c := f.beginRound(1, tc.found)
			f.endReview(c, tc.checks)
			f.reviewPass()

			want := []recordedFinding{{
				Reported: reportedFindingFacts{
					Question:    review.Defect,
					Origin:      review.Change,
					Trigger:     tc.reported,
					Consequence: review.WrongResult,
					Elsewhere:   tc.elsewhere,
				},
				ReportedDisposition: tc.reportedDisposition,
				Holds:               true,
				Checked: &checkedFindingFacts{
					Origin:      review.Change,
					Trigger:     tc.checked,
					Consequence: review.WrongResult,
					Confirmed:   tc.confirmed,
				},
				CheckedDisposition: tc.checkedDisposition,
			}}
			rounds := f.recordedRounds()
			if len(rounds) != 1 || !reflect.DeepEqual(rounds[0].Findings, want) {
				t.Fatalf("recorded rounds = %+v, want findings %+v", rounds, want)
			}
		})
	}
}

// Dropping the first finding, or pairing checks by result order, assigns
// the wrong number or correction to the finding that follows.
func TestReviewPostsRefutedFinding(t *testing.T) {
	f := setupReview(t)
	first := `{"question":"contract","at":{"path":"main.go","line":2},"origin":"change",
		"trigger":"ordinary","consequence":"data_loss","effect":"An item is lost.","on_main":"The item is kept.",
		"elsewhere":[],"evidence":"Empty input drops an item.","edit":null,"title":"Keep items on empty input",
		"done_when":"Empty input keeps all items.","carries":null}`
	found := strings.Replace(foundDefect, `"findings":[`, `"findings":[`+first+",", 1)
	_, c := f.beginRound(1, found)
	secondCheck := strings.Replace(confirmedDefect, `"finding":"1"`, `"finding":"2"`, 1)
	f.endReview(c, strings.TrimSuffix(secondCheck, "]}")+","+refutedDefect+"]}")
	f.reviewPass()

	want := []recordedFinding{
		{
			Reported: reportedFindingFacts{
				Question:    review.Contract,
				Origin:      review.Change,
				Trigger:     review.Ordinary,
				Consequence: review.DataLoss,
				Elsewhere:   []resultSite{},
			},
			ReportedDisposition: review.Block,
		},
		{
			Reported: reportedFindingFacts{
				Question:    review.Defect,
				Origin:      review.Change,
				Trigger:     review.Operator,
				Consequence: review.WrongResult,
				Elsewhere:   []resultSite{{Path: "main.go", Line: 3}, {Path: "runner.go", Line: 1}},
			},
			ReportedDisposition: review.ArchitectureFollowUp,
			Holds:               true,
			Checked: &checkedFindingFacts{
				Origin:      review.Change,
				Trigger:     review.Ordinary,
				Consequence: review.WrongResult,
				Confirmed:   []resultSite{{Path: "main.go", Line: 3}},
			},
			CheckedDisposition: review.ArchitectureFollowUp,
		},
	}
	rounds := f.recordedRounds()
	if len(rounds) != 1 || rounds[0].Verdict != review.Approve ||
		!slices.Equal(rounds[0].Dispositions, []review.Disposition{"", review.ArchitectureFollowUp}) ||
		!reflect.DeepEqual(rounds[0].Findings, want) {
		t.Fatalf("recorded rounds = %+v, want findings %+v", rounds, want)
	}
	if posts := f.repo.reviewPosts; len(posts) != 1 || len(posts[0].Findings) != 2 ||
		!posts[0].Findings[0].Refuted || posts[0].Findings[0].Reason.Markdown() != "The caller accepts empty input." ||
		posts[0].Findings[1].Disposition != review.ArchitectureFollowUp {
		t.Fatalf("review posts = %+v", posts)
	}
}

// Carrying a follow-up onto an unchanged line cannot promote it to a
// block. Carrying a block respects the earlier verdict.
func TestReviewCapsLaterRoundByCarriedDisposition(t *testing.T) {
	for _, earlier := range []review.Disposition{review.FollowUp, review.Block} {
		t.Run(string(earlier), func(t *testing.T) {
			f := setupReview(t)
			f.repo.reviewLineAdded = review.OffAddedLines
			_, c := f.beginRound(1, foundDefect)
			check := confirmedBlock()
			if earlier == review.FollowUp {
				check = strings.Replace(check, `"ordinary"`, `"operator"`, 1)
			}
			f.endReview(c, check)
			f.reviewPass()

			f.repo.prs[0].HeadOID = "next"
			later := strings.NewReplacer(
				`"carries":null`, `"carries":"1"`,
				`"trigger":"operator"`, `"trigger":"ordinary"`,
				`[{"path":"main.go","line":3},{"path":"runner.go","line":1}]`, "[]",
			).Replace(foundDefect)
			_, c = f.beginRound(3, later)
			f.endReview(c, confirmedBlock())
			f.reviewPass()
			rounds := f.recordedRounds()
			capped := earlier == review.FollowUp
			if len(rounds) != 2 || !slices.Equal(rounds[0].Dispositions, []review.Disposition{earlier}) ||
				!slices.Equal(rounds[1].Dispositions, []review.Disposition{earlier}) ||
				slices.Contains(rounds[1].Capped, 1) != capped || (f.repo.reviewLineReads == 1) != capped ||
				f.repo.reviewPosts[1].Findings[0].Capped != capped {
				t.Fatalf("rounds = %+v, comparison calls = %d, want cap %t", rounds, f.repo.reviewLineReads, capped)
			}
			if entries := rounds[1].Findings; len(entries) != 1 ||
				entries[0].ReportedDisposition != review.Block || entries[0].CheckedDisposition != review.Block {
				t.Fatalf("later round findings = %+v, want both dispositions before the cap", entries)
			}
		})
	}
}

// Omitting empty slices or filling in absent entries on load would make
// a new review with no findings indistinguishable from a legacy record.
func TestReviewDistinguishesNoFindingsFromNoEntries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legacy bool
	}{
		{name: "no findings"},
		{name: "legacy record", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupReview(t)
			ctx := t.Context()
			f.reviewPass()
			g := f.grant(reviewer, 1)
			f.endReview(g, noReviewFindings)
			if tc.legacy {
				if err := RecordReview(ctx, f.store, issueNumber, Review{
					Generation: g.Generation,
					PR:         42,
					Head:       g.StartHead,
					Reviewer:   g.ID,
					Verdict:    review.Approve,
					Post:       github.ReviewRecord{Head: g.StartHead, Plan: "0"},
				}); err != nil {
					t.Fatal(err)
				}
			}

			postFailure := errors.New("GitHub review unavailable")
			f.repo.reviewPostErr = postFailure
			if _, err := f.reviews.reconcile(ctx, f.key); !errors.Is(err, postFailure) {
				t.Fatalf("reconcile after posting refused = %v", err)
			}
			rounds := f.recordedRounds()
			if len(rounds) != 1 || rounds[0].Post.Submitted ||
				len(rounds[0].Findings) != 0 || (rounds[0].Findings == nil) != tc.legacy {
				t.Fatalf("before publication, rounds = %#v", rounds)
			}
			f.repo.reviewPostErr = nil
			f.reviewPass()
			rounds = f.recordedRounds()
			if len(rounds) != 1 || !rounds[0].Post.Submitted || !rounds[0].Concluded ||
				len(rounds[0].Findings) != 0 || (rounds[0].Findings == nil) != tc.legacy {
				t.Fatalf("after publication, rounds = %#v", rounds)
			}
		})
	}
}

func reviewWithRefutedFinding() (found, checks string) {
	finding := foundDefect[strings.Index(foundDefect, "[{")+1 : strings.LastIndex(foundDefect, "}],")+1]
	refuted := strings.Replace(finding, "The changed parser rejects <empty> input.", "Refuted claim.", 1)
	found = strings.Replace(foundDefect, finding, refuted+","+finding, 1)
	block := strings.Replace(confirmedBlock(), `"finding":"1"`, `"finding":"2"`, 1)
	checks = strings.Replace(block, `"checks":[`, `"checks":[`+refutedDefect+",", 1)
	return found, checks
}

// A review stop must show checked facts and dispositions to either role.
// Refuting finding one must neither leak it nor shift its check to finding two.
func TestReviewStopBriefIncludesVerifiedFindings(t *testing.T) {
	for _, tc := range []struct {
		role  string
		phase Phase
	}{
		{role: planner, phase: ToPlan},
		{role: triager, phase: ToTriage},
	} {
		t.Run(tc.role, func(t *testing.T) {
			f := setupReview(t)
			ctx := t.Context()
			generation := int64(1)
			if tc.role == triager {
				a, err := f.store.GrantAttempt(ctx, controlplane.Grant{Runner: "worker", WorkItem: f.key.ID, Role: planner})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.ExpireAttempt(ctx, a.ID); err != nil {
					t.Fatal(err)
				}
				if err := RecordPlan(ctx, f.store, issueNumber, Plan{Generation: a.Generation, Text: "Keep the parser strict."}); err != nil {
					t.Fatal(err)
				}
				generation++
			}

			found, checks := reviewWithRefutedFinding()
			found = strings.Replace(found, `"open_decision":null`, `"open_decision":"Which inputs must the parser accept?"`, 1)
			_, c := f.beginRound(generation, found)
			f.endReview(c, checks)
			f.reviewPass()
			f.pass()
			f.phase(tc.phase)
			brief := f.grant(tc.role, c.Generation+1).Brief
			for _, want := range []string{
				"## Latest review\n\nVerdict `design` on head `head`",
				"### Summary\n\nFound an error.",
				"### Open decision\n\nWhich inputs must the parser accept?",
				"### Verified findings\n\nFinding 1",
				"The changed parser rejects <empty> input.",
				`"disposition":"block"`,
				`"trigger":"ordinary"`,
			} {
				if !strings.Contains(brief, want) {
					t.Errorf("brief missing %q: %s", want, brief)
				}
			}
			for _, unwanted := range []string{"Refuted claim.", `"trigger":"operator"`, "runner.go"} {
				if strings.Contains(brief, unwanted) {
					t.Errorf("brief includes %q: %s", unwanted, brief)
				}
			}
		})
	}
}

// Resuming a session must carry the same verified blockers, nits and failed
// checks as a fresh brief, and omit the finder's refuted claims.
func TestReviewFixBriefIncludesFindingsAndFailedChecks(t *testing.T) {
	f := setupReview(t, ciConfig)
	ctx := t.Context()
	a, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: f.key.ID,
		Runner:   "worker",
		Role:     implementer,
		Profile:  "fixture/write/medium",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.EndAttempt(ctx, a.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Session: "previous-session"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SettleApplied(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	found, checks := reviewWithRefutedFinding()
	found = strings.Replace(found, `],"open_decision"`, ","+cosmeticFinding+`],"open_decision"`, 1)
	nit := strings.Replace(confirmedNit, `"finding":"1"`, `"finding":"3"`, 1)
	checks = strings.TrimSuffix(checks, `]}`) + "," + nit + `]}`
	_, c := f.beginRound(2, found)
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 7, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	f.endReview(c, checks)
	f.reviewPass()
	f.pass()
	fix := f.grant(implementer, 4)
	if fix.Resume != "previous-session" {
		t.Fatalf("fix did not resume the previous session: %+v", fix)
	}
	for _, text := range []string{fix.Brief, fix.ResumeBrief} {
		if !strings.Contains(text, "The changed parser rejects <empty> input.") ||
			!strings.Contains(text, "The temporary name hides its purpose.") ||
			!strings.Contains(text, "## Failed checks") || !strings.Contains(text, "Gate ci, check CI (failure)") ||
			strings.Contains(text, "Refuted claim.") {
			t.Fatalf("fix brief = %s", text)
		}
	}
}

// A restart after recording cannot judge a second time. A restart before
// publication recovers the same round even if GitHub first refuses it.
func TestReviewRestartBetweenRecordSettlementAndPost(t *testing.T) {
	f := setupReview(t)
	ctx := t.Context()
	g, c := f.beginRound(1, foundDefect)
	f.endReview(c, confirmedBlock())
	// These dispositions differ from the current rule's architecture
	// follow-up and block, so rejudging during settlement or posting fails.
	entries := []recordedFinding{{
		Reported: reportedFindingFacts{
			Question:    review.Defect,
			Origin:      review.Change,
			Trigger:     review.Operator,
			Consequence: review.WrongResult,
			Elsewhere:   []resultSite{{Path: "main.go", Line: 3}, {Path: "runner.go", Line: 1}},
		},
		ReportedDisposition: review.Block,
		Holds:               true,
		Checked: &checkedFindingFacts{
			Origin:      review.Change,
			Trigger:     review.Ordinary,
			Consequence: review.WrongResult,
			Confirmed:   []resultSite{},
		},
		CheckedDisposition: review.FollowUp,
	}}
	if err := RecordReview(ctx, f.store, issueNumber, Review{
		Generation:   g.Generation,
		PR:           42,
		Head:         g.StartHead,
		Reviewer:     g.ID,
		Checker:      c.ID,
		Verdict:      review.Changes,
		Dispositions: []review.Disposition{review.Block},
		Findings:     entries,
		Post:         github.ReviewRecord{Head: g.StartHead, Plan: "0"},
	}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	_, item := f.phase(AtWork)
	f.requireState(g, measures.StateEnded)
	f.requireState(c, measures.StateEnded)

	f.reviews = reviewController{f.reconciler}
	cfg, _, _ := f.store.Target()
	facts, err := f.reviews.observe(ctx, f.key, item, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if settled, err := f.reviews.applyReviews(ctx, f.key, item, facts); err != nil || !settled {
		t.Fatalf("replaying recorded result settled %t, error %v", settled, err)
	}
	f.requireState(c, measures.StateSettled)
	f.requireState(g, measures.StateSettled)
	if rounds := f.recordedRounds(); len(rounds) != 1 || !reflect.DeepEqual(rounds[0].Findings, entries) {
		t.Fatalf("after settlement, rounds = %+v, want findings %+v", rounds, entries)
	}
	if len(f.repo.reviewPosts) != 0 {
		t.Fatal("settling the recorded round posted a review")
	}
	f.reviews = reviewController{f.reconciler}
	postFailure := errors.New("GitHub review unavailable")
	f.repo.reviewPostErr = postFailure
	if _, err := f.reviews.reconcile(ctx, f.key); !errors.Is(err, postFailure) {
		t.Fatalf("reconcile after posting refused = %v", err)
	}
	f.pass()
	f.phase(ToFix)
	f.repo.reviewPostErr = nil
	checkFailure := errors.New("GitHub review check unavailable")
	f.repo.reviewCheckErr = checkFailure
	if _, err := f.reviews.reconcile(ctx, f.key); !errors.Is(err, checkFailure) {
		t.Fatalf("reconcile after check refused = %v", err)
	}
	f.reviews = reviewController{f.reconciler}
	f.repo.reviewCheckErr = nil
	for range 2 {
		f.reviewPass()
		rounds := f.recordedRounds()
		if len(rounds) != 1 || !rounds[0].Post.Submitted || !rounds[0].Concluded ||
			!reflect.DeepEqual(rounds[0].Findings, entries) ||
			len(f.repo.reviewPosts) != 2 || len(f.repo.reviewChecks) != 2 {
			t.Fatalf("rounds = %+v, want findings %+v, post calls = %d, check calls = %d",
				rounds, entries, len(f.repo.reviewPosts), len(f.repo.reviewChecks))
		}
	}
}

func TestReviewControllerOwnsFailedAttemptSettlement(t *testing.T) {
	f := setupReview(t)
	g, c := f.beginRound(1, foundDefect)
	f.sync(controlplane.AttemptReport{ID: c.ID, Generation: c.Generation, Result: &controlplane.AttemptResult{Outcome: measures.OutcomeFailed}})
	f.pass()
	f.pass()
	f.requireState(g, measures.StateEnded)
	f.requireState(c, measures.StateEnded)
	f.reviewPass()
	f.requireState(c, measures.StateSettled)
	f.requireState(g, measures.StateEnded)
	f.reviewPass()
	f.grant(checker, 3)
}

func TestReviewRejectsInvalidStoredResults(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	bad := f.grant(reviewer, 1)
	f.endReview(bad, `{"summary":"An invalid review.","findings":1}`)
	f.reviewPass()
	if a := f.requireState(bad, measures.StateSettled); a.Outcome != measures.OutcomeFailed {
		t.Fatalf("invalid reviewer outcome = %s", a.Outcome)
	}
	g, c := f.beginRound(2, foundDefect)
	f.endReview(c, `{"checks":[]}`)
	f.reviewPass()
	if a := f.requireState(c, measures.StateSettled); a.Outcome != measures.OutcomeFailed {
		t.Fatalf("invalid checker outcome = %s", a.Outcome)
	}
	f.requireState(g, measures.StateEnded)
	f.reviewPass()
	retry := f.requireState(f.grant(checker, 4), measures.StateOpen)
	if retry.ReviewAttempt != g.ID || len(f.recordedRounds()) != 0 {
		t.Fatalf("checker retry = %+v", retry.Grant)
	}
}

func TestReviewSupersedesUnverifiedHead(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.endReview(g, foundDefect)
	f.repo.prs[0].HeadOID = "next"
	f.reviewPass()
	a := f.requireState(g, measures.StateSettled)
	if a.Outcome != measures.OutcomeDone || len(f.recordedRounds()) != 0 || len(f.repo.reviewPosts) != 0 {
		t.Fatalf("superseded result had effects: %+v", a)
	}
	f.reviewPass()
	if next := f.grant(reviewer, 2); next.StartHead != "next" {
		t.Fatalf("next review starts at %s", next.StartHead)
	}
}

func TestReviewAppliesCompletedCheckerAcrossClassChange(t *testing.T) {
	f := setupReview(t, "[risk]\nlabel = \"risk/change\"")
	_, c := f.beginRound(1, foundDefect)
	f.endReview(c, confirmedBlock())
	f.repo.prs[0].Labels = []string{"risk/change"}
	f.reviewPass()
	rounds := f.recordedRounds()
	if len(rounds) != 1 || rounds[0].Verdict != review.Changes || rounds[0].Risky || rounds[0].Concluded ||
		len(f.repo.reviewPosts) != 1 || len(f.repo.reviewChecks) != 0 {
		t.Fatalf("class change yielded rounds %+v and checks %+v", rounds, f.repo.reviewChecks)
	}
	f.reviewPass()
	f.grant(riskyReviewer, 3)
}

// A new round on the same head must update the checkpointed review check.
func TestReviewReusesCheckForNewRoundOnSameHead(t *testing.T) {
	f := setupReview(t, "[risk]\nlabel = \"risk/change\"")
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.endReview(g, noReviewFindings)
	f.reviewPass()

	f.repo.prs[0].Labels = []string{"risk/change"}
	f.reviewPass()
	risky := f.grant(riskyReviewer, 2)
	f.endReview(risky, noReviewFindings)
	f.reviewPass()
	f.reviewPass()
	if !slices.Equal(f.repo.reviewCheckIDs, []int64{1, 1}) ||
		!strings.Contains(f.repo.reviewChecks[1].Summary, f.repo.ReviewHTMLURL(42, 2)) {
		t.Fatalf("check inputs = %v and %+v", f.repo.reviewCheckIDs, f.repo.reviewChecks)
	}
}

// Reject publishing an old verdict for a current head after a replan or a
// replacement pull request. The original review still belongs in its history.
func TestReviewPublicationSkipsSupersededVerdictOnCurrentHead(t *testing.T) {
	for _, scenario := range []string{"replacement plan", "replacement PR"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupReview(t)
			ctx := t.Context()
			found := strings.Replace(foundDefect, `"open_decision":null`, `"open_decision":"Which inputs must the parser accept?"`, 1)
			g, c := f.beginRound(1, found)
			f.endReview(c, confirmedBlock())
			postFailure := errors.New("GitHub review unavailable")
			f.repo.reviewPostErr = postFailure
			if _, err := f.reviews.reconcile(ctx, f.key); !errors.Is(err, postFailure) {
				t.Fatalf("initial review publication = %v, want %v", err, postFailure)
			}
			f.pass()
			f.phase(ToPlan)

			switch scenario {
			case "replacement plan":
				if err := RecordPlan(ctx, f.store, issueNumber, Plan{Generation: c.Generation + 1, Head: g.StartHead, Text: "Accept empty inputs."}); err != nil {
					t.Fatal(err)
				}
			case "replacement PR":
				old := &f.repo.prs[0]
				next := *old
				old.State = "CLOSED"
				next.Number++
				f.repo.prs = append(f.repo.prs, next)
			}
			f.repo.reviewPostErr = nil
			f.reviewPass()
			rounds := f.recordedRounds()
			if len(rounds) != 1 || rounds[0].Verdict != review.Design || !rounds[0].Post.Submitted ||
				rounds[0].Concluded || len(f.repo.reviewChecks) != 0 {
				t.Fatalf("superseded rounds = %+v, published checks = %+v", rounds, f.repo.reviewChecks)
			}
		})
	}
}

// A refutation with no explanation cannot remove the finding from the verdict.
func TestReviewRejectsBlankRefutationReason(t *testing.T) {
	for _, reason := range []string{"", "   "} {
		t.Run(fmt.Sprintf("reason %q", reason), func(t *testing.T) {
			f := setupReview(t)
			g, c := f.beginRound(1, foundDefect)
			refuted := strings.Replace(refutedDefect, "The caller accepts empty input.", reason, 1)
			f.endReview(c, `{"checks":[`+refuted+`]}`)
			f.reviewPass()
			if a := f.requireState(c, measures.StateSettled); a.Outcome != measures.OutcomeFailed {
				t.Fatalf("checker outcome = %s, want failed", a.Outcome)
			}
			f.requireState(g, measures.StateEnded)
			if len(f.recordedRounds()) != 0 || len(f.repo.reviewPosts) != 0 {
				t.Fatal("published a review based on an unexplained refutation")
			}
			f.reviewPass()
			retry := f.requireState(f.grant(checker, 3), measures.StateOpen)
			if retry.ReviewAttempt != g.ID {
				t.Fatalf("checker retry names %q, want %q", retry.ReviewAttempt, g.ID)
			}
		})
	}
}

// A reported empty quote must survive conversion into the posted review.
func TestReviewPreservesBlankLineEditQuote(t *testing.T) {
	f := setupReview(t)
	found := strings.Replace(foundDefect, `"wrong_result"`, `"cosmetic"`, 1)
	found = strings.Replace(found, `"edit":null`, `"edit":[
		{"at":{"path":"main.go","line":2},"text":null,"replace":["// note"]},
		{"at":{"path":"main.go","line":2},"text":"","replace":[]}
	]`, 1)
	_, c := f.beginRound(1, found)
	f.endReview(c, strings.Replace(confirmedBlock(), `"wrong_result"`, `"cosmetic"`, 1))
	f.reviewPass()

	if rounds := f.recordedRounds(); len(rounds) != 1 || len(rounds[0].Findings) != 1 ||
		!rounds[0].Findings[0].Reported.HasEdit {
		t.Fatalf("recorded rounds = %+v, want a finding with an edit", rounds)
	}
	posts := f.repo.reviewPosts
	if len(posts) != 1 || len(posts[0].Findings) != 1 || posts[0].Findings[0].Disposition != review.Nit {
		t.Fatalf("posted reviews = %+v", posts)
	}
	edits := posts[0].Findings[0].Edit
	if len(edits) != 2 || edits[0].Before != nil || edits[1].Before == nil || edits[1].Before.Markdown() != "" {
		t.Fatalf("insert and blank-line deletion did not retain distinct quotes: %+v", edits)
	}
}
