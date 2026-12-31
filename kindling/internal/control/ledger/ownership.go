package ledger

import (
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/review/ownership"
	"github.com/katl-dev/orchestrator/roles"
)

// OwnershipAccount is an author's whole account of the decisions a head
// changes, with the evidence for every completed or deferred repair.
type OwnershipAccount struct {
	roles.DecisionOwners
	Repairs []RepairEvidence `json:"repairs"`
}

// RepairEvidence is a reported repair and its latest check by Kindling.
// Observed.SourceRevision is where the retired literals were first found, and
// later accounts of the same repair keep it.
type RepairEvidence struct {
	roles.OwnershipRepair
	Observed ownership.RepairVerification `json:"observed"`
}

// Reported returns the account in the form an author reports it.
func (a OwnershipAccount) Reported() roles.AuthorOwnership {
	out := roles.AuthorOwnership{DecisionOwners: a.DecisionOwners, Repairs: []roles.OwnershipRepair{}}
	for _, r := range a.Repairs {
		out.Repairs = append(out.Repairs, r.OwnershipRepair)
	}
	return out
}

// Ownership returns the latest checked account on the head's authorship chain.
// Mechanical rewrites without an account carry the earlier one.
func (l Ledger) Ownership(head string) *OwnershipAccount {
	author, rewrites := l.Authorship(head, config.RoleImplementer, false)
	for _, a := range slices.Backward(rewrites) {
		if a.Ownership != nil {
			return a.Ownership
		}
	}
	if author != nil {
		return author.Ownership
	}
	return nil
}
