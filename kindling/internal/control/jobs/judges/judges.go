// Package judges chooses the profile of a role that judges a pull request's head
// and says how its model family relates to the writer's. When a head is judged,
// and what a verdict means, are not its decisions.
package judges

import (
	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Chooser chooses the profiles of the judging roles.
type Chooser struct {
	cfg func() *config.Config
}

// New returns a chooser over the configured roles.
func New(cfg func() *config.Config) Chooser { return Chooser{cfg: cfg} }

// Family returns the model family of a configured profile.
func (c Chooser) Family(profile string) string {
	_, m := c.cfg().Profile(profile)
	return m.Family
}

// Profile picks the profile of a role that judges the pull request's head,
// preferring a family other than that of whoever wrote it.
func (c Chooser) Profile(o issue.Snapshot, role, previous string) (string, error) {
	return shared.SelectIndependent(c.cfg().Roles[role].Profiles, o.Ledger.Writer(o.PR.Head.SHA), previous, c.Family)
}

// Relation says how the family of profile relates to the writer's: "same" or
// "unknown" with the writer's profile, and nothing when they differ.
func (c Chooser) Relation(writer *string, profile string) (relation, author string) {
	switch shared.RelateFamilies(writer, profile, c.Family) {
	case shared.SameFamily:
		return "same", *writer
	case shared.AuthorUnknown:
		return "unknown", *writer
	default:
		return "", ""
	}
}
