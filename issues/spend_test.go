package issues

import (
	"testing"

	"github.com/katl-dev/orchestrator/review"
)

// Reject rounded comparisons, exclusive limits and ceiling precedence when
// the current cap is already reached.
func TestAssessSpend(t *testing.T) {
	for _, tc := range []struct {
		name                string
		total, ceiling, cap float64
		want                SpendOutcome
	}{
		{"initial ordinary", 0, 5, 20, BelowLimits},
		{"rounds to ceiling", 4.999, 5, 20, BelowLimits},
		{"at ordinary ceiling", 5, 5, 20, AtCeiling},
		{"rounds to cap", 19.999, 5, 20, AtCeiling},
		{"at ordinary cap", 20, 5, 20, AtCap},
		{"below risky ceiling", 9.999, 10, 40, BelowLimits},
		{"at risky ceiling", 10, 10, 40, AtCeiling},
		{"below risky cap", 39.999, 10, 40, AtCeiling},
		{"at risky cap", 40, 10, 40, AtCap},
		{"overshoots both", 41, 10, 40, AtCap},
		{"zero cap stops first grant", 0, 5, 0, AtCap},
		{"lower cap", 3, 5, 3, AtCap},
		{"equal limits", 5, 5, 5, AtCap},
		{"raised current risk retains ceiling", 5, 5, 40, AtCeiling},
		{"lowered current cap wins", 8, 10, 5, AtCap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AssessSpend(tc.total, tc.ceiling, tc.cap); got != tc.want {
				t.Errorf("AssessSpend(%g, %g, %g) = %v, want %v", tc.total, tc.ceiling, tc.cap, got, tc.want)
			}
		})
	}
}

func finishingFixture(pr int) admissionFixture {
	f := admissionFixture{binding: SpendBinding{Scope: "scope", Plan: "plan", Workflow: "workflow", PR: pr, Head: "approved"}}
	f.approve("approved review")
	return f
}

func (f *admissionFixture) approve(id string) {
	f.history.Verdicts = append(f.history.Verdicts, SpendVerdict{
		ID:        id,
		Binding:   f.binding,
		Delivery:  f.prior,
		Verdict:   review.Approve,
		MoveCount: len(f.history.Moves),
	})
	f.sequence, f.prior = SpendSequence{Route: ApprovedDelivery, Anchor: id}, id
}

func (f *admissionFixture) move(kind SpendMoveKind, head, grant string) *SpendHeadMove {
	f.history.Moves = append(f.history.Moves, SpendHeadMove{
		Kind:        kind,
		From:        f.binding,
		Head:        head,
		GrantID:     grant,
		AfterGrants: len(f.history.Grants),
	})
	f.binding.Head = head
	return &f.history.Moves[len(f.history.Moves)-1]
}

// Reject both requiring a current-head approval to spend and admitting on a
// favourable reviewer response while confirmed blocking findings remain.
func TestSpendAdmissionFinishingExamples(t *testing.T) {
	for _, tc := range []struct {
		name                string
		pr                  int
		total, ceiling, cap float64
		setup               func(*admissionFixture)
		stage               SpendStage
		want                SpendPath
	}{
		{
			name:    "1403 queue repair and conflict rebase",
			pr:      1569,
			total:   5.09,
			ceiling: 5,
			cap:     20,
			setup: func(f *admissionFixture) {
				f.move(SpendCIMove, "queue timeout repair", "CI repair").CIFailure = "required queue check timed out"
				f.move(SpendRebaseMove, "conflict rebase", "earlier rebase")
			},
			stage: SpendRisk,
			want:  SpendException,
		},
		{"42 conflict rebase due", 1237, 10.44, 10, 40, nil, SpendRebase, SpendException},
		{
			name:    "982 one remaining blocker",
			pr:      1525,
			total:   10.01,
			ceiling: 10,
			cap:     40,
			setup: func(f *admissionFixture) {
				v := &f.history.Verdicts[0]
				v.Verdict = review.Changes
				v.Findings = []SpendCheckedFinding{{ScopeFinding: ScopeFinding{ID: "remaining defect", Disposition: review.Block}}}
			},
			stage: SpendReviewer,
			want:  SpendCeilingPath,
		},
		{
			name:    "1113 defects and a design question",
			pr:      1260,
			total:   6.87,
			ceiling: 5,
			cap:     40,
			setup: func(f *admissionFixture) {
				v := &f.history.Verdicts[0]
				v.Verdict = review.Design
				v.Findings = []SpendCheckedFinding{
					{ScopeFinding: ScopeFinding{ID: "first defect", Disposition: review.Block}},
					{ScopeFinding: ScopeFinding{ID: "second defect", Disposition: review.Block}},
				}
			},
			stage: SpendReviewer,
			want:  SpendCeilingPath,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := finishingFixture(tc.pr)
			if tc.setup != nil {
				tc.setup(&f)
			}
			r := f.request(tc.stage)
			if tc.stage == SpendRebase {
				r = f.startRebase()
			}
			r.Spend = AssessSpend(tc.total, tc.ceiling, tc.cap)
			f.requirePath(t, r, tc.want)
			got := AssessSpendAdmission(r, f.history)
			if got.StartFinishing != (tc.want == SpendException) || got.Reason == "" {
				t.Fatalf("unexpected finishing decision %+v", got)
			}
		})
	}
}

// Reject stale or mixed evidence and keep stronger stops on their own routes.
func TestSpendAdmissionFinishingEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*admissionFixture, *SpendRequest)
		want   SpendPath
	}{
		{
			"no plan",
			func(f *admissionFixture, r *SpendRequest) {
				f.history.Verdicts[0].Binding.Plan, r.Step.Binding.Plan = "", ""
			},
			SpendException,
		},
		{"workflow changed", func(_ *admissionFixture, r *SpendRequest) { r.Step.Binding.Workflow = "revised" }, SpendCeilingPath},
		{"scope changed", func(_ *admissionFixture, r *SpendRequest) { r.Step.Binding.Scope = "revised" }, SpendCeilingPath},
		{"plan changed", func(_ *admissionFixture, r *SpendRequest) { r.Step.Binding.Plan = "revised" }, SpendCeilingPath},
		{"PR replaced", func(_ *admissionFixture, r *SpendRequest) { r.Step.Binding.PR++ }, SpendCeilingPath},
		{"closed PR", func(_ *admissionFixture, r *SpendRequest) { r.Step.Binding.PR = 0 }, SpendCeilingPath},
		{"push missing", func(_ *admissionFixture, r *SpendRequest) { r.Step.Binding.Head = "unrecorded" }, SpendCeilingPath},
		{
			"unrelated push",
			func(f *admissionFixture, r *SpendRequest) {
				f.move(SpendUnrelatedMove, "other change", "")
				r.Step.Binding = f.binding
			},
			SpendCeilingPath,
		},
		{
			"gap in moves",
			func(f *admissionFixture, r *SpendRequest) {
				f.binding.Head = "missing push"
				f.move(SpendRebaseMove, "rebased", "rebase")
				r.Step.Binding = f.binding
			},
			SpendCeilingPath,
		},
		{
			"missing CI failure",
			func(f *admissionFixture, r *SpendRequest) {
				f.move(SpendCIMove, "CI repair", "fixer")
				r.Step.Binding = f.binding
			},
			SpendCeilingPath,
		},
		{
			"mixed CI and review fix",
			func(f *admissionFixture, r *SpendRequest) {
				m := f.move(SpendCIMove, "mixed fix", "fixer")
				m.CIFailure, m.OtherAssignment = "required CI failed", true
				r.Step.Binding = f.binding
			},
			SpendCeilingPath,
		},
		{
			"rejected review",
			func(f *admissionFixture, _ *SpendRequest) {
				f.history.Verdicts = append(f.history.Verdicts, SpendVerdict{ID: "later rejection", Verdict: review.Changes})
			},
			SpendCeilingPath,
		},
		{
			"single favourable review",
			func(f *admissionFixture, _ *SpendRequest) {
				f.history.Verdicts[0].Verdict = ""
			},
			SpendCeilingPath,
		},
		{"confirmed blocker", func(_ *admissionFixture, r *SpendRequest) { r.ConfirmedBlocker = true }, SpendCeilingPath},
		{"recorded fault", func(_ *admissionFixture, r *SpendRequest) { r.RecordedFault = true }, SpendCeilingPath},
		{"positive scope decision", func(_ *admissionFixture, r *SpendRequest) { r.PositiveScope = true }, SpendCeilingPath},
		{"resolution in progress", func(_ *admissionFixture, r *SpendRequest) { r.ResolutionPending = true }, SpendCeilingPath},
		{"cap crossing", func(_ *admissionFixture, r *SpendRequest) { r.Spend = AssessSpend(20, 5, 20) }, SpendCapPath},
		{"merge ready", func(_ *admissionFixture, r *SpendRequest) { r.WithoutModel = true }, SpendWithoutModel},
		{
			"ready with scope decision",
			func(_ *admissionFixture, r *SpendRequest) {
				r.WithoutModel, r.PositiveScope = true, true
			},
			SpendCeilingPath,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := finishingFixture(1569)
			r := f.request(SpendRisk)
			tc.change(&f, &r)
			f.requirePath(t, r, tc.want)
			if got := AssessSpendAdmission(r, f.history); got.Reason == "" {
				t.Fatal("missing reason for admission")
			}
		})
	}
}

// Reject renewing the pass on another head or risk class, or ignoring the
// resolver, fallback and reviewer grants already charged to the pass.
func TestSpendAdmissionFinishingReplay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fallback bool
	}{{"carried review", false}, {"full review fallback", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := finishingFixture(1237)
			risk := f.request(SpendRisk)
			f.grant("starting head risk judgment", risk, SpendSucceeded)

			job := f.startRebase()
			f.requirePath(t, job, SpendException)
			job.Spend = BelowLimits // An accounting correction cannot renew the pass.
			if got := AssessSpendAdmission(job, f.history); got.Path != SpendException || got.StartFinishing {
				t.Fatalf("active pass after correction = %+v", got)
			}
			f.grant("rebase", job, SpendInFlight)
			for _, turn := range []struct {
				id    string
				stage SpendStage
			}{{"resolver", SpendResolver}, {"rebase check repair", SpendRebaseFixer}} {
				r := f.request(turn.stage)
				r.Step.Predecessor = "rebase"
				f.requirePath(t, r, SpendException)
				record := f.grant(turn.id, r, SpendInFlight)
				r.GrantID = turn.id
				got := AssessSpendAdmission(r, f.history)
				if got.Path != SpendRecorded || !got.Resume || got.Member.Stage != turn.stage {
					t.Fatalf("same grant replay = %+v", got)
				}
				record.State = SpendSucceeded
				r.GrantID = ""
				f.requirePath(t, r, SpendCeilingPath)
			}

			push := verifiedSpendPush(job)
			push.Invalidated = []SpendMember{{Stage: SpendRisk}}
			f.history.Grants[1].State, f.history.Grants[1].Push = SpendSucceeded, &push
			f.move(SpendRebaseMove, push.Head, "rebase")
			f.requirePath(t, f.startRebase(), SpendCeilingPath)
			f.requirePath(t, f.request(SpendRisk), SpendException)
			f.grant("rebased head risk judgment", f.request(SpendRisk), SpendSucceeded)
			f.requirePath(t, f.request(SpendRisk), SpendCeilingPath)

			r := f.request(SpendRechecker)
			f.requirePath(t, r, SpendException)
			recheck := f.grant("recheck", r, SpendSucceeded)
			f.requirePath(t, r, SpendCeilingPath)
			if tc.fallback {
				recheck.State = SpendFailed
				f.requirePath(t, f.request(SpendReviewer), SpendCeilingPath)
				recheck.State = SpendFallback
				for _, member := range []string{"general", "risky change"} {
					r := f.request(SpendReviewer)
					r.Step.Member.Member = member
					f.requirePath(t, r, SpendException)
					f.grant(member, r, SpendSucceeded)
					f.requirePath(t, r, SpendCeilingPath)
				}
				r = f.request(SpendChecker)
				r.Step.Predecessor = "risky change"
				f.requirePath(t, r, SpendException)
				f.grant("checked verdict", r, SpendSucceeded)
			}
			ready := f.request(SpendOther)
			ready.WithoutModel = true
			f.requirePath(t, ready, SpendWithoutModel)
			original := f.sequence
			f.approve("later approval")
			f.requirePath(t, f.startRebase(), SpendCeilingPath)
			nits := f.request(SpendNits)
			nits.Step.Sequence = original
			f.requirePath(t, nits, SpendException)
			if AssessSpendAdmission(nits, f.history).StartFinishing {
				t.Fatal("later approval renewed the active pass")
			}
			f.history.ResetAt = len(f.history.Grants)
			next := f.startRebase()
			f.requirePath(t, next, SpendException)
			if !AssessSpendAdmission(next, f.history).StartFinishing {
				t.Fatal("fresh maintainer allowance did not open a pass")
			}
		})
	}
}

// Reject losing an ordinary rebase when its resolver is the first step that
// needs the pass, or following a CI-only repair made after the pass started.
func TestSpendAdmissionFinishingPriorRebase(t *testing.T) {
	f := finishingFixture(1237)
	job := f.startRebase()
	job.Spend = BelowLimits
	f.requirePath(t, job, SpendOrdinary)
	f.grant("ordinary rebase", job, SpendInFlight)
	resolver := f.request(SpendResolver)
	resolver.Step.Predecessor = "ordinary rebase"
	f.requirePath(t, resolver, SpendException)
	f.grant("resolver at crossing", resolver, SpendSucceeded)
	push := verifiedSpendPush(job)
	f.history.Grants[0].State, f.history.Grants[0].Push = SpendSucceeded, &push
	f.move(SpendRebaseMove, push.Head, "ordinary rebase")
	f.requirePath(t, f.request(SpendRechecker), SpendException)
	f.requirePath(t, f.startRebase(), SpendCeilingPath)
	for _, stage := range []SpendStage{SpendPlanner, SpendAuthor, SpendOther} {
		f.requirePath(t, f.request(stage), SpendCeilingPath)
	}
	f.move(SpendCIMove, "late CI repair", "CI repair").CIFailure = "required check failed"
	f.requirePath(t, f.request(SpendReviewer), SpendCeilingPath)
}

// An untagged due step uses the substantive verdict and a stopped pass
// returns its recorded reason at the ceiling.
func TestSpendAdmissionSelectsFinishing(t *testing.T) {
	f := finishingFixture(1237)
	r := f.startRebase()
	r.Step.Sequence = SpendSequence{}
	got := AssessSpendAdmission(r, f.history)
	if got.Path != SpendException || got.Sequence != f.sequence || !got.StartFinishing {
		t.Fatalf("untagged rebase = %+v, want a new pass bound to the approval", got)
	}
	f.history.FinishingStop = "The rebase needs an author hand-back."
	got = AssessSpendAdmission(r, f.history)
	if got.Path != SpendCeilingPath || got.Reason != "The rebase needs an author hand-back." {
		t.Fatalf("stopped pass = %+v, want original reason", got)
	}
}

// A rejected pass must stop model grants at the ceiling while an ordinary
// approval can still make a later delivery ready to merge.
func TestSpendAdmissionModelFreeAfterFinishingStops(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop string
	}{
		{"recorded stop", "The delivery review rejected the change."},
		{"replayed rejection", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := finishingFixture(1237)
			f.grant("finishing risk judgment", f.request(SpendRisk), SpendSucceeded)
			f.history.Verdicts = append(f.history.Verdicts, SpendVerdict{
				ID:      "rejection",
				Binding: f.binding,
				Verdict: review.Changes,
			})
			f.history.FinishingStop = tc.stop
			fix := f.request(SpendAuthor)
			fix.Spend, fix.Step.Sequence = AssessSpend(6, 10, 40), SpendSequence{}
			f.requirePath(t, fix, SpendOrdinary)
			f.grant("ordinary fix", fix, SpendSucceeded)
			f.move(SpendUnrelatedMove, "fixed head", "ordinary fix")
			f.approve("independent approval")

			f.requirePath(t, f.startRebase(), SpendCeilingPath)
			ready := f.request(SpendOther)
			ready.Spend, ready.WithoutModel = AssessSpend(10.5, 10, 40), true
			f.requirePath(t, ready, SpendWithoutModel)
			ready.Step.Sequence = SpendSequence{}
			f.requirePath(t, ready, SpendWithoutModel)
			ready.ResolutionPending = true
			f.requirePath(t, ready, SpendCeilingPath)
			ready.ResolutionPending, ready.ConfirmedBlocker = false, true
			f.requirePath(t, ready, SpendCeilingPath)
		})
	}
}

// A later rejection ends finishing, but can independently support a
// verified narrowing if the ordinary triage was granted below the ceiling.
func TestSpendAdmissionNarrowingAfterFinishing(t *testing.T) {
	narrowed := narrowedReplanFixture()
	f := finishingFixture(narrowed.binding.PR)
	f.grant("finishing risk judgment", f.request(SpendRisk), SpendSucceeded)
	f.history.Verdicts = append(f.history.Verdicts, narrowed.history.Verdicts...)
	f.requirePath(t, f.request(SpendReviewer), SpendCeilingPath)
	triage := SpendRequest{Spend: BelowLimits, Step: narrowed.history.Grants[0].Step, Slots: 1}
	f.requirePath(t, triage, SpendOrdinary)
	narrowed.history.Grants = append(f.history.Grants, narrowed.history.Grants...)
	narrowed.history.Verdicts = f.history.Verdicts
	narrowed.history.FinishingStop = "The delivery review rejected the change."
	narrowed.requirePath(t, narrowed.request(SpendPlanner), SpendException)
}

// Reject counting an advisory stage as a new round on a trigger, treating an
// ordinary advisory refusal as fatal, or letting a common failure pass.
func TestSpendAdmissionFinishingAdvisory(t *testing.T) {
	for _, tc := range []struct {
		name          string
		commonFailure bool
	}{{"advisory exhaustion", false}, {"common failure", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := finishingFixture(1569)
			r := f.request(SpendScout)
			r.Spend = BelowLimits
			f.grant("ordinary first scout", r, SpendFailed)
			r.Spend, r.Slots = AtCeiling, 2
			f.requirePath(t, r, SpendCeilingPath)
			r.Step.Slot = 2
			f.requirePath(t, r, SpendException)
			f.grant("retry scout", r, SpendSucceeded)
			r = f.request(SpendArchitecture)
			f.requirePath(t, r, SpendException)
			f.grant("architecture asks for more", r, SpendSucceeded)
			r = f.request(SpendScout)
			r.Step.Trigger = SpendMoreTrigger
			f.requirePath(t, r, SpendException)
			r.GrantID = "retry scout"
			if got := AssessSpendAdmission(r, f.history); got.Path != SpendRecorded || got.Resume {
				t.Fatalf("grant reused for another trigger = %+v", got)
			}
			r.GrantID = ""
			f.grant("wider scout", r, SpendSucceeded)
			f.requirePath(t, r, SpendCeilingPath)
			r = f.request(SpendArchitecture)
			r.Step.Trigger, r.Slots = SpendMoreTrigger, 2
			f.requirePath(t, r, SpendException)
			f.grant("wider architecture fenced", r, SpendFailed)
			r.Step.Slot = 2
			f.requirePath(t, r, SpendException)
			f.grant("wider architecture expires", r, SpendFailed)
			r.Step.Slot++
			f.requirePath(t, r, SpendCeilingPath)

			r = f.request(SpendReviewer)
			f.requirePath(t, r, SpendException)
			f.grant("reviewer reports structure", r, SpendSucceeded)
			r = f.request(SpendScout)
			r.Step.Trigger = SpendStructureTrigger
			f.requirePath(t, r, SpendException)
			f.grant("extra structural scout refused", r, SpendFailed).CommonFailure = tc.commonFailure
			f.requirePath(t, r, SpendCeilingPath)
			r = f.request(SpendChecker)
			r.Step.Predecessor = "reviewer reports structure"
			want := SpendException
			if tc.commonFailure {
				want = SpendCeilingPath
			}
			f.requirePath(t, r, want)
		})
	}
}

// Reject spending the finishing allowance as part of first review or a
// narrowing. Their approvals independently qualify a finishing pass.
func TestSpendAdmissionFinishingAfterOtherAllowances(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func() admissionFixture
	}{
		{"760 first scout", func() admissionFixture { return firstReviewFixture(1681) }},
		{"1397 verified narrowing", narrowedReplanFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.make()
			if f.sequence.Route == NarrowedReplan {
				r := f.request(SpendPlanner)
				f.requirePath(t, r, SpendException)
				p := f.grant("narrower plan", r, SpendSucceeded)
				f.binding.Plan, f.prior = "new plan", p.ID
				p.Result = f.binding
				r = f.request(SpendAuthor)
				f.requirePath(t, r, SpendException)
				a := f.grant("narrower delivery", r, SpendSucceeded)
				f.binding.Head, f.prior = "narrowed head", a.ID
				a.Result = f.binding
			}
			r := f.request(SpendScout)
			f.requirePath(t, r, SpendException)
			f.grant("first scout", r, SpendSucceeded)
			f.approve("delivery approved")
			f.requirePath(t, f.startRebase(), SpendException)
			f.requirePath(t, r, SpendCeilingPath)
		})
	}
}

// A nit's grant is spent when it drops and a published nit may restore only
// its source. Neither operation buys a new review or nit attempt.
func TestSpendAdmissionFinishingNits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		published bool
	}{{"dropped", false}, {"published then restored", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := finishingFixture(1237)
			nits := f.request(SpendNits)
			f.requirePath(t, nits, SpendException)
			grant := f.grant("nit edit", nits, SpendFailed)
			if tc.published {
				grant.State = SpendSucceeded
				f.move(SpendNitMove, "nit head", "nit edit")
				f.requirePath(t, f.request(SpendReviewer), SpendCeilingPath)
				ready := f.request(SpendOther)
				ready.WithoutModel = true
				f.requirePath(t, ready, SpendWithoutModel)
				restore := f.move(SpendNitRestore, nits.Step.Binding.Head, "nit edit")
				restore.GrantID = "other edit"
				ready.Step.Binding = f.binding
				f.requirePath(t, ready, SpendCeilingPath)
				restore.GrantID = "nit edit"
				f.requirePath(t, ready, SpendWithoutModel)
			}
			f.requirePath(t, nits, SpendCeilingPath)
		})
	}
}

// Restoring the rebased head preserves the prior re-check and leaves the
// pass's own rebase available.
func TestSpendAdmissionFinishingAfterNitRestore(t *testing.T) {
	f := finishingFixture(1237)
	job := f.startRebase()
	job.Spend = BelowLimits
	push := verifiedSpendPush(job)
	f.grant("ordinary rebase", job, SpendSucceeded).Push = &push
	f.move(SpendRebaseMove, push.Head, "ordinary rebase")

	recheck := f.request(SpendRechecker)
	recheck.Spend = BelowLimits
	f.grant("re-check holds", recheck, SpendSucceeded)
	nits := f.request(SpendNits)
	nits.Spend = BelowLimits
	f.grant("nit edit", nits, SpendSucceeded)
	f.move(SpendNitMove, "nit head", "nit edit")
	f.move(SpendNitRestore, push.Head, "nit edit")

	next := f.startRebase()
	f.requirePath(t, next, SpendException)
	if !AssessSpendAdmission(next, f.history).StartFinishing {
		t.Fatal("the earlier ordinary rebase must leave the finishing pass available")
	}
	recheck.Spend = AtCeiling
	f.requirePath(t, recheck, SpendCeilingPath)
}
