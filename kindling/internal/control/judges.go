package control

import (
	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// judges chooses the profile of a role that judges a head and says how its
// model family relates to the writer's.
type judges struct {
	cfg func() *config.Config
}

// family returns the model family of a configured profile.
func (j judges) family(profile string) string {
	_, m := j.cfg().Profile(profile)
	return m.Family
}

// profile picks the profile of a role that judges the pull request's head,
// preferring a family other than that of whoever wrote it.
func (j judges) profile(o issue.Snapshot, role, previous string) (string, error) {
	return shared.SelectIndependent(j.cfg().Roles[role].Profiles, o.Ledger.Writer(o.PR.Head.SHA), previous, j.family)
}

func (j judges) relation(writer *string, profile string) (relation, author string) {
	switch shared.RelateFamilies(writer, profile, j.family) {
	case shared.SameFamily:
		return "same", *writer
	case shared.AuthorUnknown:
		return "unknown", *writer
	default:
		return "", ""
	}
}
