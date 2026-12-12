package control

import (
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// verdicts is what the trusted logins' reviews of a pull request say now: the
// commits that approving verdicts were given on, and the verdicts that ask for
// changes. It is read from GitHub on every pass and never stored, so a
// dismissed review or a later request for changes withdraws an approval.
type verdicts struct {
	approvals []github.Review
	requests  []github.Review
}

// reviewVerdicts reads each trusted login's verdict: its latest review that
// approves, requests changes or is dismissed. A dismissed review is no verdict,
// and does not bring an earlier approval back. A comment review changes
// nothing. The bot account never counts, even when it is listed as trusted:
// GitHub rejects its approval of its own pull request, and an approval from a
// bot account is no one's reading of the change.
//
// Deliberate duplication: controlplane/ownpaths/approval.go has the account-ID
// reviewVerdicts. Joining it and sameChange is worth it when kindling compares
// account IDs and reads changes from GitHub.
func reviewVerdicts(reviews []github.Review, trusted []string, bot string) verdicts {
	latest := map[string]github.Review{}
	for _, r := range reviews {
		login := r.User.Login
		if login == bot || !slices.Contains(trusted, login) {
			continue
		}
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
		default:
			continue
		}
		if prior, ok := latest[login]; ok && r.SubmittedAt.Before(prior.SubmittedAt) {
			continue
		}
		latest[login] = r
	}
	var v verdicts
	for _, login := range slices.Sorted(maps.Keys(latest)) {
		switch r := latest[login]; r.State {
		case "APPROVED":
			v.approvals = append(v.approvals, r)
		case "CHANGES_REQUESTED":
			v.requests = append(v.requests, r)
		}
	}
	return v
}
