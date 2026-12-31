package ledger

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

// ReplacementOffer records the evidence and allowance at grant. It remains
// in the issue's ledger even when the triager chose a different action.
type ReplacementOffer struct {
	Source     ScopeSource              `json:"source"`
	Repository string                   `json:"repository"`
	Base       string                   `json:"base"`
	Diagnosis  string                   `json:"diagnosis"`
	Allowance  issues.DivisionAllowance `json:"allowance"`
	FilingCap  int                      `json:"filing_cap"`
	Findings   []issues.ScopeFinding    `json:"findings"`
}

type ReplacementAnswer struct {
	Parts        []ReplacementPartAnswer        `json:"parts"`
	Criteria     []ReplacementCriterionAnswer   `json:"criteria"`
	Requirements []ReplacementRequirementAnswer `json:"requirements"`
	Findings     []ReplacementFindingAnswer     `json:"findings"`
}

type ReplacementPartAnswer struct {
	Key     string                 `json:"key"`
	Draft   ReplacementDraftAnswer `json:"draft"`
	Outcome string                 `json:"outcome"`
	Design  string                 `json:"design"`
}

type ReplacementDraftAnswer struct {
	Kind           string                  `json:"kind"`
	Title          string                  `json:"title"`
	Body           string                  `json:"body"`
	Defect         string                  `json:"defect"`
	KindlingChange bool                    `json:"kindling_change"`
	Workflow       *roles.OperatorWorkflow `json:"workflow"`
}

type ReplacementCriterionAnswer struct {
	Item    int    `json:"item"`
	Quote   string `json:"quote"`
	PartKey string `json:"part_key"`
}

type ReplacementRequirementAnswer struct {
	Quote    string   `json:"quote"`
	PartKeys []string `json:"part_keys"`
}

type ReplacementFindingAnswer struct {
	FindingID string `json:"finding_id"`
	PartKey   string `json:"part_key"`
	Case      string `json:"case"`
}

func (a *ReplacementAnswer) Supplied() bool {
	return a != nil && (a.Parts != nil || a.Criteria != nil || a.Requirements != nil || a.Findings != nil)
}

func (l Ledger) OfferedReviewedReplacement() bool {
	for _, a := range l.Attempts {
		if a.TriageTarget != nil && a.TriageTarget.ReviewReplacement != nil {
			return true
		}
	}
	return false
}

// PendingReviewedReplacement keeps a chosen decision across a release and
// temporary hold. A refusal before effects and completion consume the choice.
func (l Ledger) PendingReviewedReplacement() *Attempt {
	for i := l.LastIndex(); i >= 0; i = l.LastIndex() {
		a := &l.Attempts[i]
		switch a.Outcome {
		case OutcomeRaised, OutcomeEscalated, OutcomeReleased:
			l.Attempts = l.Attempts[:i]
			continue
		case OutcomeDone:
			if a.Purpose == PurposeCeilingTriage && a.Triage != nil && a.Triage.Action == TriageReplace {
				return a
			}
		}
		break
	}
	return nil
}

// DeliveryWait protects a verified transfer even when the next issue read is
// stale or a later delivery attempt replaces the ordinary prerequisite grant.
type DeliveryWait struct {
	Blocker       int  `json:"blocker"`
	CompletedOnly bool `json:"completed_only,omitempty"`
}

func (l *Ledger) AddDeliveryWait(w DeliveryWait) {
	for i := range l.DeliveryWaits {
		if l.DeliveryWaits[i].Blocker == w.Blocker {
			l.DeliveryWaits[i].CompletedOnly = l.DeliveryWaits[i].CompletedOnly || w.CompletedOnly
			return
		}
	}
	l.DeliveryWaits = append(l.DeliveryWaits, w)
}

func (l *Ledger) TransferDeliveryWait(old int, w DeliveryWait) {
	l.AddDeliveryWait(w)
	l.DeliveryWaits = slices.DeleteFunc(l.DeliveryWaits, func(recorded DeliveryWait) bool {
		return recorded.Blocker == old
	})
	l.ReleaseRecordedBlocker(old)
}

// ReleaseRecordedBlocker settles an ordinary prerequisite in the last grant.
func (l *Ledger) ReleaseRecordedBlocker(old int) {
	if grant := l.LastGrant(); grant != nil && slices.Contains(grant.unreleasedBlockers(), old) {
		grant.ReleasedBlockers = append(grant.ReleasedBlockers, old)
	}
}

func (l Ledger) ReviewedReplacementAt(grant time.Time) *Attempt {
	for _, a := range l.Attempts {
		if a.Started.Equal(grant) && a.Triage != nil && a.Triage.Action == TriageReplace {
			return &a
		}
	}
	return nil
}
