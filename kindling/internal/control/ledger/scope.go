package ledger

import (
	"time"

	"github.com/katl-dev/orchestrator/issues"
)

type ScopeSource struct {
	Issue       string    `json:"issue"`
	PR          int       `json:"pr"`
	Head        string    `json:"head"`
	Target      string    `json:"target"`
	Plan        time.Time `json:"plan,omitzero"`
	Requirement time.Time `json:"requirement,omitzero"`
	Author      time.Time `json:"author,omitzero"`
	Review      time.Time `json:"review,omitzero"`
	Reviewed    bool      `json:"reviewed"`
}

type ScopeRejection struct {
	Review   time.Time             `json:"review"`
	Head     string                `json:"head"`
	Known    bool                  `json:"known"`
	Findings []issues.ScopeFinding `json:"findings,omitempty"`
}

type ScopeEvidence struct {
	Source       ScopeSource              `json:"source"`
	Base         string                   `json:"base,omitempty"`
	Observations issues.ScopeObservations `json:"observations"`
	Rejections   []ScopeRejection         `json:"rejections,omitempty"`
	Checked      []string                 `json:"checked,omitempty"`
}

func (e *ScopeEvidence) QualifiesEarly() bool {
	var rounds [][]issues.ScopeFinding
	for _, r := range e.Rejections {
		rounds = append(rounds, r.Findings)
	}
	return issues.AssessScopeEarly(e.Observations, rounds)
}
