package issues

import (
	"testing"

	"github.com/katl-dev/orchestrator/review"
)

type admissionFixture struct {
	history  SpendHistory
	sequence SpendSequence
	binding  SpendBinding
	prior    string
}

func firstReviewFixture(pr int) admissionFixture {
	binding := SpendBinding{Scope: "scope", Plan: "plan", PR: pr, Head: "delivered"}
	return admissionFixture{
		history: SpendHistory{Grants: []SpendGrant{
			{ID: "lost", Step: SpendStep{Member: SpendMember{Stage: SpendAuthor}}, State: SpendFailed},
			{ID: "delivery", Step: SpendStep{Member: SpendMember{Stage: SpendAuthor}}, State: SpendSucceeded, Result: binding},
		}},
		sequence: SpendSequence{Route: FirstReview, Anchor: "delivery"},
		binding:  binding,
		prior:    "delivery",
	}
}

func narrowedReplanFixture() admissionFixture {
	old := SpendBinding{Scope: "old scope", Plan: "old plan", PR: 1682, Head: "rejected head"}
	evidence := &SpendNarrowingEvidence{
		Action:          "change",
		PRDisposition:   "keep",
		VerifiedRewrite: true,
		AppliedScope:    "narrower scope",
		OldPlanText:     "Catch a risk label between queue and grant.",
		AppliedBody:     "The queue-to-grant risk-label race is accepted. Check consistent facts at queue time.",
		ObligationQuote: "Catch a risk label between queue and grant.",
		FindingID:       "stale facts",
		FindingQuote:    "The grant uses stale risk facts.",
		ExclusionQuote:  "The queue-to-grant risk-label race is accepted.",
		Explanation:     "Queue-time consistency addresses the governing decision.",
		RemainingWork:   "Check consistent facts at queue time.",
	}
	return admissionFixture{
		history: SpendHistory{
			Grants: []SpendGrant{{
				ID:        "triage",
				Step:      SpendStep{Binding: old, Member: SpendMember{Stage: SpendTriage}, Predecessor: "third rejection"},
				AtGrant:   new(BelowLimits),
				State:     SpendSucceeded,
				Narrowing: evidence,
			}},
			Verdicts: []SpendVerdict{
				{ID: "first rejection", Verdict: review.Changes},
				{ID: "second rejection", Verdict: review.Changes},
				{
					ID:      "third rejection",
					Binding: old,
					Verdict: review.Changes,
					Findings: []SpendCheckedFinding{{
						ScopeFinding: ScopeFinding{ID: "stale facts", Disposition: review.Block},
						Text:         "The grant uses stale risk facts.",
					}},
				},
			},
		},
		sequence: SpendSequence{Route: NarrowedReplan, Anchor: "triage"},
		binding:  SpendBinding{Scope: "narrower scope", PR: old.PR, Head: old.Head},
		prior:    "triage",
	}
}

func (f *admissionFixture) request(stage SpendStage) SpendRequest {
	return SpendRequest{
		Spend: AtCeiling,
		Slots: 1,
		Step: SpendStep{
			Sequence:    f.sequence,
			Binding:     f.binding,
			Member:      SpendMember{Stage: stage},
			Slot:        1,
			Predecessor: f.prior,
		},
	}
}

func (f *admissionFixture) grant(id string, request SpendRequest, state SpendGrantState) *SpendGrant {
	f.history.Grants = append(f.history.Grants, SpendGrant{
		ID:      id,
		Step:    request.Step,
		AtGrant: &request.Spend,
		State:   state,
	})
	return &f.history.Grants[len(f.history.Grants)-1]
}

func (f *admissionFixture) requirePath(t *testing.T, request SpendRequest, want SpendPath) {
	t.Helper()
	got := AssessSpendAdmission(request, f.history)
	if got.Path != want {
		t.Fatalf("admission for stage %v, slot %d = %+v, want path %v", request.Step.Member, request.Step.Slot, got, want)
	}
	if want == SpendException && (got.Sequence != request.Step.Sequence || got.Member != request.Step.Member) {
		t.Fatalf("exception = %+v, want sequence %+v and member %+v", got, request.Step.Sequence, request.Step.Member)
	}
}

// Reject holding a completed first delivery or an evidenced narrowing solely
// because its next step costs money above the lower limit.
func TestSpendAdmissionExamples(t *testing.T) {
	for _, tc := range []struct {
		name                string
		total, ceiling, cap float64
		pr                  int
	}{
		{"760 after splits", 5.24, 5, 20, 1681},
		{"583 after a split", 5.29, 5, 20, 1722},
		{"1469 after a lost author", 6, 5, 20, 1741},
		{"1397 after ordinary triage at 9.71", 10.39, 10, 40, 1682},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, stage := firstReviewFixture(tc.pr), SpendScout
			if tc.pr == 1682 {
				f, stage = narrowedReplanFixture(), SpendPlanner
			}
			request := f.request(stage)
			request.Spend = AssessSpend(tc.total, tc.ceiling, tc.cap)
			f.requirePath(t, request, SpendException)
		})
	}
}

// Reject restarting a credited sequence at a later crossing, including when
// an ordinary planner, author or reviewer already used its step.
func TestSpendAdmissionCrossings(t *testing.T) {
	for _, crossing := range []struct {
		name  string
		stage SpendStage
	}{
		{"planning", SpendAuthor},
		{"implementation", SpendReviewer},
		{"review", SpendChecker},
	} {
		t.Run(crossing.name, func(t *testing.T) {
			f := narrowedReplanFixture()
			outcome := BelowLimits
			for _, next := range []struct {
				id    string
				stage SpendStage
			}{
				{"plan", SpendPlanner},
				{"author", SpendAuthor},
				{"reviewer", SpendReviewer},
				{"checker", SpendChecker},
			} {
				request := f.request(next.stage)
				if next.stage == crossing.stage {
					outcome = AtCeiling
				}
				request.Spend = outcome
				if next.stage == SpendChecker {
					request.Step.Predecessor = "reviewer"
				}
				want := SpendOrdinary
				if outcome == AtCeiling {
					want = SpendException
					stale := request
					stale.Step.Predecessor = "uncredited result"
					f.requirePath(t, stale, SpendCeilingPath)
				}
				f.requirePath(t, request, want)
				g := f.grant(next.id, request, SpendSucceeded)
				switch next.stage {
				case SpendPlanner:
					f.binding.Plan, f.prior = "revised plan", g.ID
					g.Result = f.binding
				case SpendAuthor:
					f.binding.Head, f.prior = "revised delivery", g.ID
					g.Result = f.binding
				}
				request.Spend = AtCeiling
				f.requirePath(t, request, SpendCeilingPath)
			}
			f.requirePath(t, f.request(SpendOther), SpendCeilingPath)
			f.requirePath(t, f.request(SpendAuthor), SpendCeilingPath)
		})
	}
}

// Reject evidence from another plan, unchecked findings, invented quotations
// and a triage whose decision or rewrite could not qualify.
func TestSpendAdmissionNarrowingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*SpendGrant, *SpendVerdict, *SpendRequest)
	}{
		{"ordinary triage only", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.AtGrant = new(AtCeiling) }},
		{"missing spend at triage grant", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.AtGrant = nil }},
		{"applied rewrite", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.VerifiedRewrite = false }},
		{"change only", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.Action = "redo" }},
		{"kept PR", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.PRDisposition = "close" }},
		{"rejection required", func(_ *SpendGrant, v *SpendVerdict, _ *SpendRequest) { v.Verdict = review.Approve }},
		{"checked blocker required", func(_ *SpendGrant, v *SpendVerdict, _ *SpendRequest) { v.Findings[0].Disposition = review.FollowUp }},
		{"recorded source scope", func(_ *SpendGrant, v *SpendVerdict, _ *SpendRequest) { v.Binding.Scope = "other scope" }},
		{"recorded old plan", func(_ *SpendGrant, v *SpendVerdict, _ *SpendRequest) { v.Binding.Plan = "other plan" }},
		{"recorded review", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Step.Predecessor = "second rejection" }},
		{"missing obligation", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.ObligationQuote = " " }},
		{
			"different obligation",
			func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) {
				g.Narrowing.ObligationQuote = "Catch risk labels."
			},
		},
		{"missing finding", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.FindingQuote = "" }},
		{"different finding", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.FindingQuote = "Stale facts." }},
		{"missing exclusion", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.ExclusionQuote = "" }},
		{
			"different exclusion",
			func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) {
				g.Narrowing.AppliedBody = "Catch the same race."
			},
		},
		{"missing explanation", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.Explanation = "" }},
		{"missing remaining work", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.RemainingWork = "" }},
		{"unauthorized requirement change", func(g *SpendGrant, _ *SpendVerdict, _ *SpendRequest) { g.Narrowing.RequirementChanged = true }},
		{"stale applied scope", func(_ *SpendGrant, _ *SpendVerdict, r *SpendRequest) { r.Step.Binding.Scope = "other body" }},
		{"unrelated head", func(_ *SpendGrant, _ *SpendVerdict, r *SpendRequest) { r.Step.Binding.Head = "other head" }},
		{"unrelated PR", func(_ *SpendGrant, _ *SpendVerdict, r *SpendRequest) { r.Step.Binding.PR++ }},
		{"wrong predecessor", func(_ *SpendGrant, _ *SpendVerdict, r *SpendRequest) { r.Step.Predecessor = "other decision" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := narrowedReplanFixture()
			request := f.request(SpendPlanner)
			tc.change(&f.history.Grants[0], &f.history.Verdicts[2], &request)
			f.requirePath(t, request, SpendCeilingPath)
		})
	}
}

// Reject allocating a new allowance for a new head or plan, using an
// exception for approved delivery, or overriding a cap or recorded resolution.
func TestSpendAdmissionPrecedenceAndReset(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*admissionFixture, *SpendRequest)
		want   SpendPath
	}{
		{
			"cap precedes resolution",
			func(_ *admissionFixture, r *SpendRequest) {
				r.Spend, r.ResolutionPending = AtCap, true
			},
			SpendCapPath,
		},
		{"risk raise", func(_ *admissionFixture, r *SpendRequest) { r.Spend = AssessSpend(6, 10, 40) }, SpendOrdinary},
		{"recorded resolution", func(_ *admissionFixture, r *SpendRequest) { r.ResolutionPending = true }, SpendCeilingPath},
		{
			"recorded resolution after risk raise",
			func(_ *admissionFixture, r *SpendRequest) {
				r.ResolutionPending, r.Spend = true, BelowLimits
			},
			SpendCeilingPath,
		},
		{"approved continuation", func(_ *admissionFixture, r *SpendRequest) { r.Step.Sequence.Route = ApprovedDelivery }, SpendCeilingPath},
		{
			"delivery credited to approved continuation",
			func(f *admissionFixture, _ *SpendRequest) {
				f.history.Grants[1].Step.Sequence.Route = ApprovedDelivery
			},
			SpendCeilingPath,
		},
		{"stale scope", func(_ *admissionFixture, r *SpendRequest) { r.Step.Binding.Scope = "rewritten" }, SpendCeilingPath},
		{"stale plan", func(_ *admissionFixture, r *SpendRequest) { r.Step.Binding.Plan = "replanned" }, SpendCeilingPath},
		{"stale author", func(_ *admissionFixture, r *SpendRequest) { r.Step.Sequence.Anchor = "lost" }, SpendCeilingPath},
		{"review fix", func(_ *admissionFixture, r *SpendRequest) { r.Step.Member.Stage = SpendOther }, SpendCeilingPath},
		{
			"prior rejection hidden by replan and PR change",
			func(f *admissionFixture, _ *SpendRequest) {
				f.history.Verdicts = []SpendVerdict{{Binding: SpendBinding{Scope: "old", Plan: "old", PR: 10, Head: "old head"}, Verdict: review.Changes}}
			},
			SpendCeilingPath,
		},
		{
			"reset retains verdict",
			func(f *admissionFixture, _ *SpendRequest) {
				f.history.Verdicts = []SpendVerdict{{Verdict: review.Approve}}
				f.history.ResetAt = len(f.history.Grants)
			},
			SpendCeilingPath,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := firstReviewFixture(1681)
			request := f.request(SpendScout)
			tc.change(&f, &request)
			f.requirePath(t, request, tc.want)
		})
	}

	t.Run("release clears allowance for new delivery without reissuing old grants", func(t *testing.T) {
		f := firstReviewFixture(1681)
		f.grant("scout", f.request(SpendScout), SpendSucceeded)
		f.history.ResetAt = len(f.history.Grants)
		f.requirePath(t, f.request(SpendScout), SpendCeilingPath)
		f.binding.Head = "new author delivery"
		delivery := f.request(SpendAuthor)
		delivery.Step.Sequence = SpendSequence{}
		f.grant("second delivery", delivery, SpendSucceeded).Result = f.binding
		f.prior, f.sequence.Anchor = "second delivery", "second delivery"
		f.requirePath(t, f.request(SpendScout), SpendException)
		f.history.ResetAt = 0
		f.requirePath(t, f.request(SpendScout), SpendCeilingPath)
	})

	t.Run("old narrowing does not cross a reset", func(t *testing.T) {
		f := narrowedReplanFixture()
		f.history.ResetAt = 1
		f.requirePath(t, f.request(SpendPlanner), SpendCeilingPath)
	})
}

// Reject early exit after an advisory refusal, ignoring slots spent by fenced
// jobs, sharing fan-out slots, and purchasing required failures again.
func TestSpendAdmissionReviewGrants(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stage       SpendStage
		correctness SpendPath
	}{
		{"refused scout", SpendScout, SpendException},
		{"exhausted architecture", SpendArchitecture, SpendException},
		{"failed required risk judgment", SpendRisk, SpendCeilingPath},
		{"failed required wider search", SpendWiderSearch, SpendCeilingPath},
		{"failed correctness review", SpendReviewer, SpendCeilingPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := firstReviewFixture(1681)
			request := f.request(tc.stage)
			f.grant("refused", request, SpendFailed)
			request.Step.Slot++
			f.requirePath(t, request, SpendCeilingPath)
			f.requirePath(t, f.request(SpendReviewer), tc.correctness)
		})
	}

	t.Run("fan-out, cap and replay", func(t *testing.T) {
		f := firstReviewFixture(1681)
		reviewer := f.request(SpendReviewer)
		reviewer.Step.Member.Member = "correctness"
		f.grant("first reviewer", reviewer, SpendSucceeded)
		f.requirePath(t, reviewer, SpendCeilingPath)
		reviewer.Step.Member.Member = "platform"
		f.requirePath(t, reviewer, SpendException)
		checker := f.request(SpendChecker)
		checker.Step.Predecessor = "first reviewer"
		checker.Spend = AtCap
		f.requirePath(t, checker, SpendCapPath)
		checker.Spend = AtCeiling
		f.requirePath(t, checker, SpendException)
		g := f.grant("checker", checker, SpendInFlight)
		checker.GrantID = g.ID
		checker.Spend = AtCap
		got := AssessSpendAdmission(checker, f.history)
		if got.Path != SpendRecorded || !got.Resume {
			t.Fatalf("same in-flight grant = %+v, want resume", got)
		}
		checker.Step.Binding.Head = "stale"
		if got := AssessSpendAdmission(checker, f.history); got.Path != SpendRecorded || got.Resume {
			t.Fatalf("stale identity = %+v, want no grant", got)
		}
		g.State = SpendFailed
		checker.Spend = AtCeiling
		checker.GrantID = "new checker"
		checker.Step.Binding = f.binding
		checker.Step.Slot, checker.Slots = 2, 2
		f.requirePath(t, checker, SpendCeilingPath)
	})

	t.Run("risk raise keeps counting ordinary grants", func(t *testing.T) {
		f := firstReviewFixture(1681)
		f.grant("risk", f.request(SpendRisk), SpendSucceeded)
		r := f.request(SpendArchitecture)
		r.Spend = AssessSpend(6, 10, 40)
		f.requirePath(t, r, SpendOrdinary)
		f.grant("fenced architecture", r, SpendFailed)
		r.Spend = AssessSpend(10, 10, 40)
		f.requirePath(t, r, SpendCeilingPath)
		f.requirePath(t, f.request(SpendReviewer), SpendException)
	})

	t.Run("bounded advisory retry", func(t *testing.T) {
		f := firstReviewFixture(1681)
		request := f.request(SpendArchitecture)
		request.Slots = 2
		f.grant("fenced", request, SpendFailed)
		f.requirePath(t, request, SpendCeilingPath)
		request.Step.Slot++
		f.requirePath(t, request, SpendException)
		f.grant("retry failed", request, SpendFailed)
		request.Step.Slot++
		f.requirePath(t, request, SpendCeilingPath)
		f.requirePath(t, f.request(SpendReviewer), SpendException)
	})
}

// Reject spending an unused retry slot on a stage that already succeeded.
func TestSpendAdmissionRejectsCompletedReviewRetry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage SpendStage
	}{
		{"scout", SpendScout},
		{"risk judgment", SpendRisk},
		{"structural judgment", SpendStructural},
		{"architecture", SpendArchitecture},
		{"wider search", SpendWiderSearch},
		{"correctness reviewer", SpendReviewer},
		{"checker", SpendChecker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := firstReviewFixture(1681)
			request := f.request(tc.stage)
			request.Slots = 2
			if tc.stage == SpendChecker {
				f.grant("reviewer", f.request(SpendReviewer), SpendSucceeded)
				request.Step.Predecessor = "reviewer"
			}
			f.requirePath(t, request, SpendException)
			f.grant("completed", request, SpendSucceeded)

			request.Step.Slot = 2
			f.requirePath(t, request, SpendCeilingPath)
		})
	}
}

func (f *admissionFixture) startRebase() SpendRequest {
	r := f.request(SpendRebase)
	r.Step.BaseTarget = "base target"
	return r
}

func verifiedSpendPush(r SpendRequest) SpendRebasePush {
	return SpendRebasePush{
		PR:         r.Step.Binding.PR,
		SourceHead: r.Step.Binding.Head,
		BaseTarget: r.Step.BaseTarget,
		Head:       "rebased head",
	}
}

// Reject requiring an exceptional review grant before rebasing, forgetting a
// job begun below the ceiling, or renewing the sequence on the new head.
func TestSpendAdmissionRebaseOpening(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func() admissionFixture
		next SpendStage
	}{
		{"first review", func() admissionFixture { return firstReviewFixture(1681) }, SpendScout},
		{"narrowed replan", narrowedReplanFixture, SpendPlanner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.make()
			job := f.startRebase()
			f.requirePath(t, job, SpendException)
			job.Spend = BelowLimits
			f.requirePath(t, job, SpendOrdinary)
			record := f.grant("rebase", job, SpendInFlight)
			f.requirePath(t, f.request(tc.next), SpendCeilingPath)

			resolver := f.request(SpendResolver)
			resolver.Step.Predecessor = record.ID
			f.requirePath(t, resolver, SpendException)
			f.grant("resolver", resolver, SpendSucceeded)
			f.requirePath(t, resolver, SpendCeilingPath)

			fixer := f.request(SpendRebaseFixer)
			fixer.Step.Predecessor = "rebase"
			f.requirePath(t, fixer, SpendException)
			f.grant("rebase fixer", fixer, SpendSucceeded)
			f.requirePath(t, fixer, SpendCeilingPath)

			push := verifiedSpendPush(job)
			f.history.Grants[len(f.history.Grants)-3].State = SpendSucceeded
			f.history.Grants[len(f.history.Grants)-3].Push = &push
			f.binding.Head = push.Head
			f.requirePath(t, f.request(tc.next), SpendException)
			f.requirePath(t, f.startRebase(), SpendCeilingPath)
		})
	}
}

// Reject accepting an unverified push or unrelated rewrite, giving a finished
// job more model turns, and granting a successor after a rebase turn failed.
func TestSpendAdmissionRebaseEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*SpendGrant, *SpendRebasePush, *SpendRequest)
	}{
		{"job did not finish", func(g *SpendGrant, _ *SpendRebasePush, _ *SpendRequest) { g.State = SpendInFlight }},
		{"job failed", func(g *SpendGrant, _ *SpendRebasePush, _ *SpendRequest) { g.State = SpendFailed }},
		{"missing verified push", func(g *SpendGrant, _ *SpendRebasePush, _ *SpendRequest) { g.Push = nil }},
		{"push from other PR", func(_ *SpendGrant, p *SpendRebasePush, _ *SpendRequest) { p.PR++ }},
		{"push from other head", func(_ *SpendGrant, p *SpendRebasePush, _ *SpendRequest) { p.SourceHead = "other" }},
		{"push to other base", func(_ *SpendGrant, p *SpendRebasePush, _ *SpendRequest) { p.BaseTarget = "other" }},
		{"unrelated live head", func(_ *SpendGrant, _ *SpendRebasePush, r *SpendRequest) { r.Step.Binding.Head = "other" }},
		{"unrelated live PR", func(_ *SpendGrant, _ *SpendRebasePush, r *SpendRequest) { r.Step.Binding.PR++ }},
		{"head changed without push", func(_ *SpendGrant, p *SpendRebasePush, _ *SpendRequest) { p.Head = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := firstReviewFixture(1681)
			job := f.startRebase()
			record := f.grant("rebase", job, SpendSucceeded)
			push := verifiedSpendPush(job)
			record.Push = &push
			f.binding.Head = push.Head
			request := f.request(SpendReviewer)
			tc.change(record, &push, &request)
			f.requirePath(t, request, SpendCeilingPath)
		})
	}

	for _, stage := range []SpendStage{SpendResolver, SpendRebaseFixer} {
		f := firstReviewFixture(1681)
		job := f.startRebase()
		record := f.grant("rebase", job, SpendSucceeded)
		push := verifiedSpendPush(job)
		record.Push = &push
		turn := f.request(stage)
		turn.Step.Predecessor = "rebase"
		f.requirePath(t, turn, SpendCeilingPath)
		f.grant("failed turn", turn, SpendFailed)
		f.binding.Head = push.Head
		f.requirePath(t, f.request(SpendReviewer), SpendCeilingPath)
	}
}

// Reject replaying valid evidence or using invalidated findings on a verified
// successor. The rebase preserves the same credited author and round.
func TestSpendAdmissionRebaseReviewSuccessor(t *testing.T) {
	for _, makeFixture := range []func() admissionFixture{
		func() admissionFixture { return firstReviewFixture(1681) },
		narrowedReplanFixture,
	} {
		f := makeFixture()
		if f.sequence.Route == NarrowedReplan {
			plan := f.grant("plan", f.request(SpendPlanner), SpendSucceeded)
			f.binding.Plan, f.prior = "narrow plan", plan.ID
			plan.Result = f.binding
			author := f.grant("author", f.request(SpendAuthor), SpendSucceeded)
			f.binding.Head, f.prior = "narrow delivery", author.ID
			author.Result = f.binding
		}
		f.grant("scout", f.request(SpendScout), SpendSucceeded)
		f.grant("reviewer", f.request(SpendReviewer), SpendSucceeded)

		job := f.startRebase()
		f.requirePath(t, job, SpendException)
		record := f.grant("rebase", job, SpendSucceeded)
		push := verifiedSpendPush(job)
		push.Invalidated = []SpendMember{{Stage: SpendReviewer}}
		record.Push = &push
		f.binding.Head = push.Head

		f.requirePath(t, f.request(SpendScout), SpendCeilingPath)
		reviewer := f.request(SpendReviewer)
		f.requirePath(t, reviewer, SpendException)
		checker := f.request(SpendChecker)
		checker.Step.Predecessor = "reviewer"
		f.requirePath(t, checker, SpendCeilingPath)
		f.grant("successor reviewer", reviewer, SpendSucceeded)
		f.requirePath(t, reviewer, SpendCeilingPath)
		checker.Step.Predecessor = "successor reviewer"
		f.requirePath(t, checker, SpendException)
		f.requirePath(t, f.startRebase(), SpendCeilingPath)
		f.requirePath(t, f.request(SpendAuthor), SpendCeilingPath)

		for _, verdict := range []review.Verdict{review.Approve, review.Changes} {
			f.history.Verdicts = append(f.history.Verdicts, SpendVerdict{
				ID:       "verdict",
				Binding:  f.binding,
				Delivery: f.prior,
				Verdict:  verdict,
			})
			f.requirePath(t, checker, SpendCeilingPath)
			f.history.Verdicts = f.history.Verdicts[:len(f.history.Verdicts)-1]
		}
	}
}

// Reject renewing a spent narrowing while allowing the independent allowance
// after a first review has reached a rejection.
func TestSpendAdmissionSeparateAllowances(t *testing.T) {
	f := narrowedReplanFixture()
	first := firstReviewFixture(f.binding.PR)
	first.grant("scout", first.request(SpendScout), SpendSucceeded)
	f.history.Grants = append(first.history.Grants, f.history.Grants...)
	plan := f.request(SpendPlanner)
	f.requirePath(t, plan, SpendException)
	f.grant("failed planner", plan, SpendFailed)
	f.requirePath(t, plan, SpendCeilingPath)
	second := f.history.Grants[len(f.history.Grants)-2]
	second.ID = "second triage"
	f.history.Grants = append(f.history.Grants, second)
	plan.Step.Predecessor, plan.Step.Sequence.Anchor = second.ID, second.ID
	f.requirePath(t, plan, SpendCeilingPath)
}
