package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

type triageDraftResult struct {
	draftText
	BlockedBy         []int  `json:"blocked_by,omitempty"`
	Defect            string `json:"defect"`
	DefectPullRequest int    `json:"defect_pull_request,omitempty"`
}

type triageResult struct {
	Action        string             `json:"action"`
	PRDisposition string             `json:"pr_disposition"`
	Draft         *triageDraftResult `json:"draft"`
	Mode          string             `json:"mode"`
	Parts         []triagePartResult `json:"parts"`
}

func (r reconciler) fileTriagePrerequisite(ctx context.Context, source int, decision triageDecision, priority issues.Priority) (filing.Result, time.Duration, error) {
	// The recorded result is authoritative, including for decisions stored
	// before prerequisite filing was available.
	var result triageResult
	if err := json.Unmarshal(decision.Result, &result); err != nil {
		return filing.Result{}, 0, err
	}
	if result.Draft == nil || (result.Action != "task" && result.Action != "design") {
		return filing.Result{}, 0, errors.New("triage decision has no prerequisite draft")
	}
	p := result.Draft
	draft, err := p.filingDraft(fmt.Sprintf("triage-%d-prerequisite", decision.Generation), result.Action)
	if err != nil {
		return filing.Result{}, 0, err
	}
	draft.NoPlan = result.Mode == "direct"
	draft.Defect = p.Defect != "none"
	if p.Defect == "fails_check" {
		draft.Priority = priority.Option(1)
	}
	return r.filer.File(ctx, filing.Batch{Source: source, Home: source, Drafts: []filing.Draft{draft}})
}

type triagePartResult struct {
	triageDraftResult
	Key     string `json:"key"`
	Outcome string `json:"outcome"`
	Design  string `json:"design"`
}

func (p triagePartResult) checkedPart() checkedTriagePart {
	return checkedTriagePart{
		ReplacementPart: issues.ReplacementPart{
			Key:     p.Key,
			Outcome: p.Outcome,
			Design:  p.Design,
			Draft:   issues.Draft{Text: p.Text, Kind: "task", Defect: p.Defect != "none"},
		},
		Workflow:          p.Workflow,
		FailsCheck:        p.Defect == "fails_check",
		DefectPullRequest: p.DefectPullRequest,
	}
}

func triageSourceRevision(issue admission.Material) string {
	return evidenceDigest(fmt.Sprintf("%q\n%q\n%s\n%s", issue.Title.String(), issue.Body.String(),
		issue.TitleWrittenAt.UTC().Format(time.RFC3339Nano), issue.BodyWrittenAt.UTC().Format(time.RFC3339Nano)))
}

type typedNeed struct {
	Kind      string      `json:"kind"`
	Missing   string      `json:"missing"`
	Blocks    string      `json:"blocks"`
	Why       string      `json:"why"`
	Issue     json.Number `json:"issue"`
	Tried     string      `json:"tried"`
	State     string      `json:"state"`
	Concluded string      `json:"concluded"`
	Suggest   string      `json:"suggest"`
	Category  string      `json:"category"`
	Steps     string      `json:"steps"`
}

type stoppedResult struct {
	Status string    `json:"status"`
	Need   typedNeed `json:"need"`
}

func isAuthor(role string) bool {
	switch role {
	case planner, implementer, debugger, investigator:
		return true
	}
	return false
}

func authorStop(a controlplane.AttemptRecord) bool {
	if !isAuthor(a.Role) || a.Outcome != measures.OutcomeStopped || a.EnvironmentError != "" {
		return false
	}
	// Runner-enforced limits can stop an attempt without a typed need.
	switch a.Need {
	case "", measures.NeedNoProgress, measures.NeedRoundLimit:
		// A stored agent stop may have a malformed or missing reported kind.
		// Its result still identifies it as a stop requiring validation.
		var result struct{ Status string }
		return json.Unmarshal(a.Result, &result) == nil && result.Status == "stopped"
	}
	return true
}

func validateStop(a controlplane.AttemptRecord) (typedNeed, error) {
	if _, err := validateStoredResult(a); err != nil {
		return typedNeed{}, err
	}
	var result stoppedResult
	if err := json.Unmarshal(a.Result, &result); err != nil {
		return typedNeed{}, err
	}
	if result.Status != "stopped" {
		return typedNeed{}, invalidStop("status", "must match the reported stop")
	}
	if result.Need.Kind != a.Need {
		return typedNeed{}, invalidStop("need.kind", "must match the reported need")
	}
	return result.Need, nil
}

func invalidStop(path, message string) error {
	return &roles.Invalid{Problems: []roles.Problem{{Path: path, Message: message}}}
}

const (
	invalidStopHeading    = "The stopped attempt recorded an invalid need"
	oversizedTriageReason = "The triage evidence was too large to brief."
)

type workStop struct {
	attempt      controlplane.AttemptRecord
	review       Review
	reviewWhat   string
	need         typedNeed
	phase        Phase
	grantTriager bool
	holdReason   string
}

func (s workStop) cause() string {
	if s.review.Generation != 0 {
		return fmt.Sprintf("review-%d", s.review.Generation)
	}
	return s.attempt.ID
}

func canChangePlan(plan Plan) bool {
	return plan.Generation != 0 && strings.TrimSpace(plan.Text) != ""
}

func appliedAuthor(a controlplane.AttemptRecord) bool {
	return isAuthor(a.Role) && a.State == measures.StateSettled && a.Settlement == measures.SettlementApplied &&
		a.EnvironmentError == "" && !failed(a)
}

func (f Facts) latestAuthor() (latest controlplane.AttemptRecord) {
	for _, a := range f.Attempts {
		if a.JourneyRequestGeneration == f.journeyRequestGeneration && appliedAuthor(a) && a.Generation > latest.Generation {
			latest = a
		}
	}
	return latest
}

// releasedThrough maps the last release to the item's attempt generations.
// A hold prevents new grants but can overlap an already running attempt.
func (f Facts) releasedThrough() int64 {
	if f.lastRelease.IsZero() {
		return 0
	}
	var generation int64
	for _, a := range f.Attempts {
		if !a.Granted.After(f.lastRelease) {
			generation = max(generation, a.Generation)
		}
	}
	return generation
}

// plannedSinceRelease decides planner-first routing: a misclassified issue
// gets one plan before triage. Callers set the exclusive upper bound.
func (f Facts) plannedSinceRelease(before int64) bool {
	releasedThrough := f.releasedThrough()
	return slices.ContainsFunc(f.Plans, func(plan Plan) bool {
		return releasedThrough < plan.Generation && plan.Generation < before
	})
}

func (f Facts) stopRoute(a controlplane.AttemptRecord) workStop {
	if !authorStop(a) || slices.Contains(f.releasedStops, a.ID) {
		return workStop{}
	}
	need, err := validateStop(a)
	if err != nil {
		return workStop{attempt: a, phase: WaitMaintainer}
	}
	stop := workStop{attempt: a, need: need, phase: ToTriage}
	switch need.Kind {
	case "maintainer":
		stop.phase = WaitMaintainer
	case "prerequisite", "design":
	case "handover":
		if need.Suggest != "design" && need.Suggest != "split" {
			return workStop{}
		}
		if a.Role == implementer {
			if !f.plannedSinceRelease(a.Generation) {
				stop.phase = ToPlan
			}
		}
	default:
		return workStop{}
	}
	return stop
}

// plannerFirstStop traces a planner-only retry back to the implementer stop
// that required a plan. An applied planner stop that has its own route, a
// completed plan, or any intervening author delivery ends that chain.
func (f Facts) plannerFirstStop(before int64) workStop {
	for _, a := range slices.Backward(f.Attempts) {
		if a.Generation >= before {
			continue
		}
		if a.JourneyRequestGeneration != f.journeyRequestGeneration {
			continue
		}
		if a.Role == triager && a.EnvironmentError == "" {
			break
		}
		if !appliedAuthor(a) {
			continue
		}
		stop := f.stopRoute(a)
		if a.Role == planner && a.Outcome == measures.OutcomeStopped && stop.phase == "" &&
			!slices.Contains(f.releasedStops, a.ID) {
			continue
		}
		if stop.phase == ToPlan {
			return stop
		}
		break
	}
	return workStop{}
}

// stoppedWork derives the route from durable records. Once a stop has a
// triager, later hold releases must not change that stop's route to planning.
func (f Facts) stoppedWork(latest controlplane.AttemptRecord) workStop {
	stop := f.stopRoute(latest)
	if stop.phase == "" && latest.Role == planner && latest.Outcome == measures.OutcomeStopped &&
		!slices.Contains(f.releasedStops, latest.ID) {
		stop = f.plannerFirstStop(latest.Generation)
	}
	return f.resolveStop(stop, latest.Generation)
}

// resolveStop associates a stop with its subsequent triager or planner retries.
func (f Facts) resolveStop(stop workStop, plannerAfter int64) workStop {
	generation := stop.attempt.Generation
	if stop.review.Generation != 0 {
		generation = stop.review.Generation
	}
	if stop.phase == ToTriage || stop.phase == ToPlan {
		for _, a := range f.Attempts {
			if a.JourneyRequestGeneration != f.journeyRequestGeneration || a.Role != triager || a.Generation <= generation ||
				a.EnvironmentError != "" || a.Triage != nil && a.Triage.Stop != stop.cause() {
				continue
			}
			stop.phase = ToTriage
			for _, decision := range f.triageDecisions {
				if decision.Generation != a.Generation {
					continue
				}
				if decision.Input != nil && decision.Input.Stop != stop.cause() {
					break
				}
				if decision.Progress.Completed || decision.Progress.Superseded {
					return workStop{}
				}
				return stop
			}
			// A recorded decision keeps the item in triage until it is carried out.
			if a.State == measures.StateExpired || a.State == measures.StateSettled {
				stop.phase = WaitMaintainer
			}
			return stop
		}
	}
	switch stop.phase {
	case ToPlan:
		count := 0
		for i := len(f.Attempts) - 1; i >= 0; i-- {
			a := f.Attempts[i]
			if a.Generation <= plannerAfter {
				break
			}
			if a.JourneyRequestGeneration != f.journeyRequestGeneration || a.Role != planner || a.EnvironmentError != "" {
				continue
			}
			if !failed(a) {
				break
			}
			count++
			if count == failuresBeforeDebugger {
				stop.phase = WaitMaintainer
				stop.holdReason = "The planner attempts ended without a plan."
				break
			}
		}
	case ToTriage:
		if slices.Contains(f.activeStopHolds, stop.cause()) {
			stop.phase = WaitMaintainer
			stop.holdReason = oversizedTriageReason
		} else {
			stop.grantTriager = true
		}
	}
	return stop
}

// latestReview supplies the most recent review for the brief.
func (f Facts) latestReview() (latest Review) {
	for _, r := range f.Reviews {
		if r.Generation > latest.Generation {
			latest = r
		}
	}
	if latest.Generation == 0 && f.CarriedReview != nil {
		latest = *f.CarriedReview
	}
	return latest
}

// reviewStop resolves rule 14 separately so that replan and queue rules
// retain their precedence over review stops.
func (f Facts) reviewStop() workStop {
	_, cycle := f.planCycle()
	r := f.verdictReview()
	design := r.Verdict == review.Design
	if !design {
		var reached bool
		r, reached = f.reviewLimitReached(cycle)
		if !reached {
			return workStop{}
		}
	}
	stop := workStop{review: r, phase: ToTriage}
	if slices.Contains(f.releasedStops, stop.cause()) {
		return workStop{}
	}
	if design {
		stop.reviewWhat = fmt.Sprintf("Review generation %d on head %s returned `design`.", stop.review.Generation, stop.review.Head)
	} else {
		stop.reviewWhat = fmt.Sprintf("The plan cycle reached %d rejecting reviews (`work.review_rounds`).", f.ReviewRounds)
	}
	// A spike is never planned, so its first review stop goes to triage.
	if !f.Spike && !f.plannedSinceRelease(math.MaxInt64) {
		stop.phase = ToPlan
	}
	return f.resolveStop(stop, stop.review.Generation)
}

func (f Facts) currentStop() workStop {
	return f.stoppedWork(f.latestAuthor())
}

func (f Facts) activeStop() workStop {
	if stop := f.currentStop(); stop.phase != "" {
		return stop
	}
	return f.reviewStop()
}

// before reconstructs the records that preceded a generation without
// modifying the slices in the current snapshot.
func (f Facts) before(generation int64) Facts {
	f.Attempts = slices.DeleteFunc(slices.Clone(f.Attempts), func(a controlplane.AttemptRecord) bool {
		return a.Generation >= generation
	})
	f.Plans = slices.DeleteFunc(slices.Clone(f.Plans), func(p Plan) bool {
		return p.Generation >= generation
	})
	f.Reviews = slices.DeleteFunc(slices.Clone(f.Reviews), func(r Review) bool {
		return r.Generation >= generation
	})
	if f.CarriedReview != nil && f.CarriedReview.Generation >= generation {
		f.CarriedReview = nil
	}
	return f
}

// The fallback plan resolves its stop and grants a first author even when
// an open PR would otherwise wait for review or checks.
func (f Facts) needsFirstAuthor(latest controlplane.AttemptRecord) bool {
	plan := latestPlan(f.Plans)
	return latest.Role == planner && latest.Outcome == measures.OutcomeDone &&
		plan.Generation == latest.Generation &&
		(f.plannerFirstStop(latest.Generation).phase == ToPlan || f.before(plan.Generation).reviewStop().phase == ToPlan) &&
		!slices.ContainsFunc(f.Attempts, func(a controlplane.AttemptRecord) bool {
			return a.Generation > plan.Generation && (a.Role == implementer || a.Role == debugger) && a.EnvironmentError == ""
		})
}

func (r reconciler) stepStopHolds(ctx context.Context, key controlplane.Key, issue int, f Facts, oversized bool, wait time.Duration) (time.Duration, error) {
	var stepErr error
	for _, cause := range f.releasedStops {
		next, err := r.decisions.WatchReleasedHold(ctx, issue, decisions.HoldStop, cause)
		wait = controlplane.Sooner(wait, next)
		stepErr = errors.Join(stepErr, err)
	}
	polled := func(state decisions.HoldState, next time.Duration, err error) {
		wait = controlplane.Sooner(wait, next)
		r.stopHoldOutcome(key, issue, state, err)
		stepErr = errors.Join(stepErr, err)
	}

	phase, _ := Compute(f)
	stop := f.activeStop()
	var polledCause string
	if oversized {
		stop.holdReason = oversizedTriageReason
	}
	if f.pendingTriage() == nil && (oversized || phase == WaitMaintainer && stop.phase == WaitMaintainer) {
		polledCause = stop.cause()
		polled(r.decisions.Hold(ctx, stop.holdRequest(issue)))
	}
	// A release of another hold can change the stop's route. Every recorded
	// active hold still needs to observe the maintainer's label removal.
	for _, cause := range f.activeStopHolds {
		if cause != polledCause {
			polled(r.decisions.PollHold(ctx, issue, decisions.HoldStop, cause))
		}
	}
	return wait, stepErr
}

// A released stop hold must reach a fresh issue read on the next pass,
// whichever path held it.
func (r reconciler) stopHoldOutcome(key controlplane.Key, issue int, state decisions.HoldState, err error) {
	if err == nil && state == decisions.Released {
		r.issues.InvalidateIssue(issue)
		r.store.Requeue(key)
	}
}

// keepStopHold holds a stop that a journey request answers to, without
// polling other holds. A repeat call with the same stop finds the same hold
// record, so it is safe across requeues and restarts.
func (r reconciler) keepStopHold(ctx context.Context, key controlplane.Key, issue int, stop workStop) (time.Duration, error) {
	state, next, err := r.decisions.Hold(ctx, stop.holdRequest(issue))
	r.stopHoldOutcome(key, issue, state, err)
	return next, err
}

var maintainerReasons = map[string]string{
	"access":       "Only the maintainer can provide the required access or credential.",
	"spend":        "Only the maintainer can authorise the required spend.",
	"requirement":  "Only the maintainer can change the north star or a stated requirement.",
	"outside":      "The work needs action outside the target repository.",
	"installation": "Only the maintainer can change the orchestrator's installation.",
}

func (s workStop) holdRequest(issue int) decisions.HoldRequest {
	req := decisions.HoldRequest{
		Number:   issue,
		Category: decisions.HoldStop,
		Cause:    s.cause(),
		Why:      "The triage attempt ended without a usable decision.",
		Steps:    "Resolve the obstacle or leave guidance on the issue for the next attempt.",
	}
	if s.holdReason != "" {
		req.Why = s.holdReason
	}
	if s.review.Generation != 0 {
		req.Heading = "A review stopped the work"
		req.What = s.reviewWhat
		return req
	}
	n := s.need
	if n.Kind == "" {
		req.Heading = invalidStopHeading
		req.What = "The stored need could not be validated."
		req.Why = "The controller needs a valid need to continue."
		req.Steps = "Check the stopped attempt and leave guidance on the issue before releasing the hold."
		return req
	}

	// The route only retains fields that passed the role template's validation.
	req.Heading = field.Neutralise(n.Missing)
	blocks, why := field.Neutralise(n.Blocks), field.Neutralise(n.Why)
	switch n.Kind {
	case "maintainer":
		req.What = blocks
		req.Why = maintainerReasons[n.Category] + "\n\n" + why
		req.Steps = field.Neutralise(n.Steps)
	case "handover":
		req.What = "The stopped attempt suggested splitting the work."
		if n.Suggest == "design" {
			req.What = "The stopped attempt suggested making a design decision."
		}
		req.What = strings.TrimSpace(strings.Join([]string{
			req.What,
			field.Neutralise(n.Tried),
			field.Neutralise(n.State),
			field.Neutralise(n.Concluded),
		}, "\n\n"))
	default:
		req.What = strings.TrimSpace(blocks + "\n\n" + why)
		if n.Issue != "" {
			req.What += fmt.Sprintf("\n\nRelated issue #%s.", n.Issue)
		}
		if req.What == "" {
			req.What = req.Heading
		}
	}
	return req
}
