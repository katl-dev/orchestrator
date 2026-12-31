package rebase

import (
	"context"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

const addDraftsNote = "Your result's drafts are added to these. Do not repeat one, and do not reuse its key. The set in force and your drafts together may not exceed limits.author_followups."

// conflictBrief asks for the replayed change's conflicts to be resolved, by the
// author once the run is escalated.
func (r *rebasing) conflictBrief(ctx context.Context) (string, error) {
	o, escalated := r.o, r.st.Escalated
	// The replay starts on the default branch, so the author's brief names
	// prerequisites present in that checkout.
	if escalated {
		base := r.base()
		o.Prerequisites = slices.Clone(o.Prerequisites)
		for i := range o.Prerequisites {
			var err error
			if o.Prerequisites[i].InHead, err = r.git.Contains(ctx, r.git.Mirror(), base, o.Prerequisites[i].Commit); err != nil {
				return "", err
			}
		}
	}
	text, err := r.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	b := brief.New(text)
	b.Conflict(o.PR.Number, r.st.Conflicted)
	b.Ownership(r.currentOwnership())
	// Only the author's result carries the drafts; the resolver's has no field
	// for them.
	if escalated {
		b.CompletedPrerequisites(o)
		if jobs := o.Ledger.CarriedGroupFailures(o.PR.Head.SHA, r.st.GroupFailed); len(jobs) > 0 {
			b.Section("CI failures")
			r.text.WriteCarriedGroupFailures(ctx, b, jobs)
		}
		if o.Review != nil && o.Review.Head == o.PR.Head.SHA && o.Review.Verdict != ledger.OutcomeApprove {
			b.Section("Review findings")
			b.Review(o.Review)
		}
		b.AuthorDrafts(o)
		b.TriageGuidance(o, o.AuthorRole())
	}
	b.Handovers(o.Ledger, o.AuthorRole())
	text, _ = b.Turn()
	return text, nil
}

// spikeBrief replaces d's brief with the investigator's, which also names what
// waits on the spike.
func (r *rebasing) spikeBrief(ctx context.Context, d *author.Delivery) (err error) {
	fix := &issue.Fix{Head: r.o.PR.Head.SHA, Conflict: true, Conflicted: r.st.Conflicted}
	d.Brief, d.Dependants, err = r.text.InvestigateBrief(ctx, r.o, fix, d.Profile)
	return err
}

// fixBrief asks the fixer to make the rebased head pass the checks again.
func (r *rebasing) fixBrief(ctx context.Context, report string) (string, error) {
	o := r.o
	text, err := r.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	how := "Its conflicts were resolved mechanically."
	if r.st.Clean {
		how = "It applied without conflicts."
	}
	b := brief.New(text)
	b.Task("Kindling rebased pull request #%d, which implements this issue, onto the\ndefault branch. %s /work holds the result, and it fails the checks:", o.PR.Number, how)
	b.Task("%s", report)
	b.Task("Make the smallest change that makes the checks pass while keeping both what\nthe default branch changed and what the pull request does.")
	b.Ownership(r.currentOwnership())
	// A design's drafts are its designer's, so the fixer returns none for it.
	if !o.Design() {
		b.Drafts(o.FollowUps, addDraftsNote)
	}
	text, _ = b.Turn()
	return text, nil
}

func (r *rebasing) currentOwnership() *ledger.OwnershipAccount {
	if r.st.Resolved != nil {
		return r.st.Resolved.Ownership
	}
	return r.o.Ledger.Ownership(r.o.PR.Head.SHA)
}
