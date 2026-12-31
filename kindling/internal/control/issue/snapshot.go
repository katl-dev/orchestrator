package issue

import (
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Snapshot is what was observed of one issue that a job, or brief text a job
// uses, reads. It joins what GitHub showed with what is recorded in the
// store. A step's rule may read it too.
type Snapshot struct {
	EpicSplit *EpicSplit    // recorded
	Suspended *SuspendedJob // recorded
	Issue     github.Issue
	// Author is the role that writes the issue's change: the designer for a
	// design issue, otherwise the implementer. Empty means the implementer.
	Author string
	// PR is the branch's open pull request, else its merged one, else nil. A
	// pull request closed without merging is ignored, so the next attempt
	// opens a new one.
	PR         *github.PR
	BranchHead string // kindling branch's commit, or empty when it does not exist

	Ledger       ledger.Ledger
	Spend        Spend           // includes the lower crossing for scope resolution
	Reviews      []Review        // every review of the PR, oldest first
	Review       *Review         // the latest applicable review, of whichever head
	Rereview     bool            // a diagnosed rejection needs a fresh review
	Plan         *Plan           // the plan in force, if its comment exists
	Replan       *ledger.Attempt // the latest accepted triage decision
	LatestReview *Review         // prior review for triage and profile selection, regardless of plan
	// PlanHistory holds the matching merges up to the job's checkout base. The
	// job reads them from Git after its checkout, so observation leaves it empty.
	PlanHistory   PlanHistory
	CI            CIState
	CIFailed      []github.Job // the failing Actions jobs, when CI is CIFailure
	Spawned       bool         // kindling filed this issue
	Generation    int          // triage filings in the chain that produced this issue
	SplitDepth    int          // divisions within this filing generation
	LandedSplits  int          // applied splits whose parts are closed as completed
	Prerequisites []MergedPrerequisite

	RealGroupFailures []github.Job // failed jobs from a real failure in a current merge group

	Scout         *ledger.Attempt
	ScoutReport   *ScoutReport // pending reports with locations in the current head
	LatestJudged  *ledger.Attempt
	Judged        []ledger.Instance
	JudgedOnHead  []ledger.Instance
	SpreadHead    spread.Head
	HeadFollowUps []Draft // author drafts that would file if this open head merged
	Risk          RiskMarks
	// Drafts and follow-ups in force. Once merged, these come from the
	// author and fixers on the merged head's rewrite chain.
	Drafts    *AttemptDrafts
	FollowUps []Draft
	// NamedOpen holds the issues still open that the prerequisite need behind a
	// released hold names, as ReleasedPrerequisite selects it.
	NamedOpen []int
}

// Spend is the issue's recorded spend against the allowances that apply to it.
type Spend struct {
	Total, Ceiling, Cap float64
	Outcome             issues.SpendOutcome
}

// CIState is what the CI jobs on the head amount to.
type CIState int

const (
	CINone CIState = iota // no CI jobs on the head yet
	CIPending
	CISuccess
	CIFailure
)

// RiskMarks is what makes the head risky. The paths and the label are the
// maintainer's and nothing clears them.
type RiskMarks struct {
	Paths []string
	Label bool
	// Judged is the attempt behind the judge's mark: its risky verdict, or its
	// last failure when it could not judge the change.
	Judged *ledger.Attempt
}

func (r RiskMarks) Risky() bool {
	return len(r.Paths) > 0 || r.Label || r.Judged != nil
}

// MergedPrerequisite is a recorded prerequisite whose merge the default branch holds.
type MergedPrerequisite struct {
	Issue  int
	Commit string
	InHead bool
}

// PlanHistory is the merges since a plan that changed files it names.
type PlanHistory struct {
	Commits []PlanCommit
	Total   int
}

// PlanCommit is one merge of a PlanHistory.
type PlanCommit struct {
	Hash, Subject string
	Paths         []string
}

// The verdicts of a closure assessment.
const (
	ClosureClose  = "close"
	ClosureStands = "stands"
	ClosureUnsure = "unsure"
)

// AuthorRole is the role whose attempts write the issue's change, are limited,
// escalated and resumed.
func (s Snapshot) AuthorRole() string {
	if s.Author == "" {
		return config.RoleImplementer
	}
	return s.Author
}

// Design reports whether the issue is labelled as a design and uses the designer.
func (s Snapshot) Design() bool { return s.AuthorRole() == config.RoleDesigner }

// DesignReview reports whether a design can use the design reviewer alone.
func (s Snapshot) DesignReview() bool { return s.Design() && !s.Ledger.OwesCodeReview() }

func (s Snapshot) Spike() bool { return s.AuthorRole() == config.RoleInvestigator }

// ReleasedPrerequisite returns the stop behind a released hold so observation
// can check whether its named prerequisites are still open.
func (s Snapshot) ReleasedPrerequisite() *ledger.Attempt {
	if s.Issue.State != "open" {
		return nil
	}
	return s.Ledger.BeforeTriage().ReleasedPrerequisite()
}

// PlanInForce reports whether the latest plan is the one the ledger's last
// planner entry wrote. The plan is recorded after its entry, so an entry
// without its plan means the planner must write it again.
// Earlier ledgers recorded the planner as the architect, which counts.
func (s Snapshot) PlanInForce() bool {
	if s.Plan == nil || s.Ledger.SupersededPlan(s.Plan.Started) {
		return false
	}
	if s.Replan != nil {
		// observe only supplies the plan named by the ledger after a replan.
		return true
	}
	planned := s.Ledger.LastPlanned()
	return planned == nil || s.Plan.Started.Equal(planned.Started)
}

// PlanScope identifies the replacement plan for deliveries and reviews. Older
// records have a zero scope and remain usable on issues without a replan.
func (s Snapshot) PlanScope() time.Time {
	if s.Replan != nil && s.Plan != nil {
		return s.Plan.Started
	}
	return time.Time{}
}

func (s Snapshot) ApplyingPlan() bool {
	return s.Replan != nil && s.Ledger.PlanApplication(s.PlanScope()) == nil
}

// AuthorDrafts returns the drafts in force: a design's, or the follow-ups of any
// other issue.
func (s Snapshot) AuthorDrafts() []Draft {
	if s.Design() {
		if s.Drafts == nil {
			return nil
		}
		return s.Drafts.Drafts
	}
	return s.FollowUps
}

func (s Snapshot) ScoutRan(head, trigger string) bool {
	return slices.ContainsFunc(s.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.Role == config.RoleScout && a.Outcome == ledger.OutcomeDone && a.Head == head && a.Trigger == trigger
	})
}

func (s Snapshot) ReadablePlan() bool {
	return s.PlanInForce() && strings.TrimSpace(s.Plan.Text) != ""
}

// Returnable reports whether the risky-change reviewer may hand the change to
// the ordinary reviewer: only the judge marked it, and no risky-change review
// of it exists to be dropped by doing so.
func (s Snapshot) Returnable() bool {
	return s.Risk.Judged != nil && len(s.Risk.Paths) == 0 && !s.Risk.Label && s.Review == nil
}

func (s Snapshot) ReviewRole() string {
	if s.DesignReview() {
		return config.RoleDesignReviewer
	}
	if s.Risk.Risky() {
		return config.RoleRiskyReviewer
	}
	return config.RoleReviewer
}

// PendingClosure reads the active decision and its assessment, if any.
// A released hold can resume a transfer or a failed assessment only when its
// original ledger entries still exist. The body marker contributes scheduling,
// not authority.
func (s Snapshot) PendingClosure() (decision, assessment *ledger.Attempt) {
	attempts := slices.DeleteFunc(slices.Clone(s.Ledger.Attempts), func(a ledger.Attempt) bool { return a.Purpose == ledger.PurposeEpicSplit })
	for n := len(attempts); n > 0; n = len(attempts) {
		last := attempts[n-1]
		if last.Outcome == ledger.OutcomeReleased {
			// A release resumes only what it held part way through.
			below := n
			for below >= 2 && attempts[below-1].Outcome == ledger.OutcomeReleased && attempts[below-2].Outcome == ledger.OutcomeEscalated {
				below -= 2
			}
			if below == n || below == 0 || attempts[below-1].Outcome != ClosureClose && !unanswered(attempts[below-1]) {
				return nil, nil
			}
			attempts = attempts[:below]
			continue
		}
		if last.ClosureFor.IsZero() {
			break
		}
		if assessment == nil && !unanswered(last) {
			assessment = &last
		}
		attempts = attempts[:n-1]
	}
	if len(attempts) == 0 {
		return nil, nil
	}
	last := &attempts[len(attempts)-1]
	if assessment != nil && !last.Started.Equal(assessment.ClosureFor) {
		return nil, nil
	}
	if last.Role != config.RoleTriager || last.Final || last.Triage == nil || last.Triage.Action != ledger.TriageClose || last.Outcome != ledger.OutcomeDone {
		return nil, nil
	}
	return last, assessment
}

// FaultRole maps a diagnosed failed rebase fixer to the author who must
// repair the delivered head. Other fixer faults retain their original role.
func (s Snapshot) FaultRole(f ledger.CeilingDiagnosis) string {
	if f.Role == config.RoleFixer && !s.Design() {
		if r := s.Ledger.FailedRebaseRepair(f.Head); r != nil &&
			(r.Started.Equal(f.Stop) || slices.ContainsFunc(f.Affected, r.Started.Equal)) {
			return s.AuthorRole()
		}
	}
	return f.Role
}

func (s Snapshot) ReplacesRole(role string) bool {
	fault, grants := s.Ledger.CeilingFault()
	started, _, _ := RecoveryResult(grants)
	return fault != nil && !started && s.FaultRole(*fault.CeilingDiagnosis) == role
}

// A checker and its reviewer are one rejected review of this head.
func (s Snapshot) RejectedAttempts() []ledger.Attempt {
	if s.PR == nil || s.LatestReview == nil || s.LatestReview.Head != s.PR.Head.SHA || s.LatestReview.Verdict == ledger.OutcomeApprove {
		return nil
	}
	var attempts []ledger.Attempt
	review := s.LatestReview
	for _, a := range slices.Backward(s.Ledger.SinceRelease()) {
		if a.Head != s.PR.Head.SHA || !a.PlanStarted.Equal(s.PlanScope()) {
			continue
		}
		if !review.Started.IsZero() {
			if a.Started.Equal(review.Started) || a.Started.Equal(review.CheckerStarted) {
				attempts = append(attempts, a)
			}
			continue
		}
		if a.Role == config.RoleChecker && len(attempts) == 0 {
			attempts = append(attempts, a)
		}
		if ledger.Reviews(a.Role) {
			return append(attempts, a)
		}
	}
	return attempts
}

// unanswered reports whether a is an assessment run that ended without an
// answer and may be run again. The one granted at the spend ceiling stands
// however it ended.
func unanswered(a ledger.Attempt) bool {
	return !a.ClosureFor.IsZero() && a.Purpose != ledger.PurposeCeilingClosure && (a.Outcome == ledger.OutcomeStopped || ledger.HarnessFailure(a.Outcome))
}

// A review includes its checker and the bounded fallback from a recheck or
// risky review that handed off without a verdict. Other steps get one grant.
func RecoveryResult(grants []ledger.Attempt) (started, finished, failed bool) {
	for _, a := range grants {
		if a.Purpose != ledger.PurposeCeilingRecovery {
			continue
		}
		started = true
		switch a.Role {
		case config.RoleRechecker:
			// A successful carry settles the review step. A refusal
			// gets the usual full review fallback on the same head.
			finished = finished || a.Outcome == ledger.OutcomeHolds
			failed = failed || a.Class().OperatorStopped
		case config.RoleChecker:
			failed = failed || a.Outcome != ledger.OutcomeVerified
		default:
			switch a.Outcome {
			case ledger.OutcomeLowRisk:
			case ledger.OutcomeDone, ledger.OutcomeApprove, ledger.OutcomeChanges, ledger.OutcomeDesign, ledger.OutcomeStructured, ledger.OutcomeRisky, ledger.OutcomeOrdinary, ledger.OutcomeMet:
				finished = true
			default:
				failed = true
			}
		}
	}
	return started, finished, failed
}

// AreaLabels are the area/ labels of an issue, which the issues filed from it
// carry too.
func AreaLabels(i github.Issue) []string {
	var areas []string
	for _, label := range i.Labels {
		if strings.HasPrefix(label.Name, "area/") {
			areas = append(areas, label.Name)
		}
	}
	return areas
}
