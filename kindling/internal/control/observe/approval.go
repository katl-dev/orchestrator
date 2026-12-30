package observe

import (
	"context"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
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

// observeApproval reads the trusted logins' reviews of a pull request that
// changes kindling's own paths. Nothing it reads is stored: each pass asks
// GitHub again, so a review that is dismissed or followed by a request for
// changes withdraws the approval at once. A request for changes submitted after
// the author attempt began is one the author has not answered, whatever a
// rebase or a resolver has since done to the diff: only a later author attempt
// answers it. It still withholds the approval until the maintainer reviews again.
func (rd *Reader) observeApproval(ctx context.Context, o *Observation, base string) error {
	head := o.PR.Head.SHA
	var err error
	if o.Change, err = rd.Git.ChangeID(ctx, base, head); err != nil {
		return err
	}
	reviews, err := rd.GitHub.Reviews(ctx, o.PR.Number)
	if err != nil {
		return err
	}
	v := reviewVerdicts(reviews, rd.TrustedLogins(), rd.Self())
	o.Requested = v.requests
	author := o.Ledger.AuthorStarted(head, o.AuthorRole())
	for _, r := range v.requests {
		if r.SubmittedAt.After(author) {
			o.Asked = true
		}
	}
	if len(v.requests) > 0 {
		return nil
	}
	for _, r := range v.approvals {
		if rd.sameChange(ctx, base, r.CommitID, head, o.Change) {
			o.MaintainerApproved = true
			break
		}
	}
	return nil
}

// sameChange says whether commit is the head or makes the head's change. A
// commit the mirror lacks, or one whose diff cannot be read, is not the same:
// the approval it carries then does not hold and the maintainer is asked again.
func (rd *Reader) sameChange(ctx context.Context, base, commit, head, change string) bool {
	if commit == "" {
		return false
	}
	if commit == head {
		return true
	}
	other, err := rd.Git.ChangeID(ctx, base, commit)
	if err != nil {
		rd.Log.Warn("compare a review's commit with the head", "commit", commit, "err", err)
		return false
	}
	return other == change
}

// observeReady reads whether the maintainer was asked to approve the head's
// change, and whether they have commented on the PR since. Only a request for
// this change counts as asking, so a changed diff is asked about again. A
// comment answers any request for the same author attempt and plan, whatever
// change it named, so a reply to an earlier request still reaches the author.
func (rd *Reader) observeReady(o *Observation, requests []issue.DisplayRecord[issue.Ready], prComments []github.Comment) {
	author := o.Ledger.AuthorStarted(o.PR.Head.SHA, o.AuthorRole())
	for _, r := range requests {
		if !r.Value.Author.Equal(author) || !r.Value.PlanStarted.Equal(o.PlanScope()) {
			continue
		}
		if r.Value.Change == o.Change {
			o.Ready = true
		}
		if slices.ContainsFunc(prComments, func(later github.Comment) bool {
			return rd.Facts.Admitted(later) && later.CreatedAt.After(r.Display.CreatedAt) && later.CreatedAt.After(author)
		}) {
			o.Asked = true
		}
	}
}
