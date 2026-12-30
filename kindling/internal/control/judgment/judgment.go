// Package judgment owns the Requirement judge's recorded judgment: which
// comments can affect it, whether it still applies to what the judge read,
// whether a maintainer reversed it and where its pull requests point to it.
// The job that asks for a judgment is jobs/requirement.
package judgment

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// GitHub is the reads a judgment is checked against.
type GitHub interface {
	Comments(ctx context.Context, n int) ([]github.Comment, error)
	Observe(ctx context.Context, n int, branch string) (github.Observation, error)
	IssueEvents(ctx context.Context, n int) ([]github.IssueEvent, error)
}

// Publisher records and publishes what a judgment settles.
type Publisher interface {
	Record(ctx context.Context, n int, edit func(*issue.Document)) error
}

// Judgments applies recorded judgments. All its fields are required.
type Judgments struct {
	GitHub    GitHub
	Publisher Publisher
	// Admitted reports whether a comment's text may reach a model.
	Admitted func(github.Comment) bool
	// Self is the account kindling acts as, and Trusted the configured logins.
	Self    func() string
	Trusted func() []string
	// Selects reports whether the issue is still admitted for work.
	Selects func(github.Issue) bool
	// Wake queues another pass over an issue.
	Wake func(n int)
}

// RequirementComments admits exactly the human comments that can affect the
// choice. The revision includes edits even when the text is restored.
func (j *Judgments) RequirementComments(ctx context.Context, n int) ([]github.Comment, error) {
	comments, err := j.GitHub.Comments(ctx, n)
	if err != nil {
		return nil, err
	}
	comments = slices.DeleteFunc(comments, func(c github.Comment) bool {
		return !j.Admitted(c) || strings.HasSuffix(c.User.Login, "[bot]") ||
			c.User.Login == j.Self() && !slices.Contains(j.Trusted(), c.User.Login)
	})
	slices.SortFunc(comments, func(a, b github.Comment) int {
		if order := a.CreatedAt.Compare(b.CreatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return comments, nil
}

// Apply settles the stored result with the currently admitted
// inputs. Recording the disposition and its keyed display together lets
// publication recover without applying a late answer or asking again. It
// returns what it observed, unrecorded, when the issue has since been held.
func (j *Judgments) Apply(ctx context.Context, o issue.Snapshot) (held *issue.Snapshot, err error) {
	last := o.Ledger.Last()
	asked := last.Requirement
	n := o.Issue.Number
	v, err := j.GitHub.Observe(ctx, n, issue.BranchName(n))
	if err != nil {
		return nil, err
	}
	v.PR = o.Ledger.WithoutCompletedPR(v.Issue, v.PR)
	if issue.Held(v.Issue, v.PR) {
		return &issue.Snapshot{Issue: v.Issue, PR: v.PR}, nil
	}
	if v.Issue.State != "open" || v.PR != nil && v.PR.Merged {
		return nil, nil
	}
	stop := o.Ledger.RequirementAuthor(asked.Stop)
	why := ""
	switch {
	case !j.Selects(v.Issue):
		why = "The issue is no longer admitted."
	case !answers.LocalRequirementStop(stop):
		why = "The original stop no longer grants local authority."
	case asked.Answer == nil || last.Outcome != ledger.OutcomeDone:
		why = "The Requirement judge did not produce a usable answer. " + last.Detail
	default:
		comments, err := j.RequirementComments(ctx, n)
		if err != nil {
			return nil, err
		}
		input := issue.RequirementInputsOf(v.Issue, v.PR, comments)
		switch {
		case asked.Inputs.Issue != input.Issue:
			why = "The admitted issue revision changed during judgment."
		case asked.Inputs.Comments != input.Comments:
			why = "The admitted issue comments changed during judgment."
		case asked.Inputs.PR != input.PR || asked.Inputs.Head != input.Head:
			why = "The open pull request or its head changed during judgment."
		}
	}

	err = j.Publisher.Record(ctx, n, func(d *issue.Document) {
		if a := d.Ledger.Last(); a == nil || !a.Started.Equal(last.Started) {
			return
		}
		entry := d.Ledger.Last().Requirement
		if entry.Disposition != "" {
			return
		}
		entry.Applied = time.Now()
		entry.Disposition, entry.Detail = ledger.RequirementHold, why
		if why == "" {
			entry.Disposition = entry.Answer.Action
		}
		switch entry.Disposition {
		case ledger.RequirementDecide:
			issue.AddRecord(&d.Requirements, entry.Stop, n, issue.KeyMarker(issue.KindRequirement, ledger.TimeKey(entry.Stop)), issue.RequirementAccount(*entry))
		case ledger.RequirementDesign:
			a := entry.Answer
			d.Ledger.Last().Need = &ledger.Need{Kind: ledger.NeedDesign, Summary: ledger.OneLine(a.Question, 120), What: a.Question, Why: a.Reason + "\n\n" + a.Evidence}
		}
	})
	if err == nil {
		j.Wake(n)
	}
	return nil, err
}

// Reversal is the trusted comment a maintainer left during the hold that ends
// l, which reverses the latest decision in force, or nil.
func (j *Judgments) Reversal(ctx context.Context, o issue.Snapshot, l ledger.Ledger) (*ledger.RequirementReversal, error) {
	active := l.RequirementDecisions()
	if len(active) == 0 {
		return nil, nil
	}
	decision := active[len(active)-1]
	// The label event can predate Kindling's first observation of a manual
	// hold. Read the interval from GitHub, with the observed hold as fallback.
	hold := l.Last()
	start := hold.Started
	since := decision.Applied
	for i := len(l.Attempts) - 2; i >= 0; i-- {
		if prior := l.Attempts[i]; prior.Outcome == ledger.OutcomeReleased {
			if prior.Started.After(since) {
				since = prior.Started
			}
			break
		}
	}
	type labelEvent struct {
		item  int
		event github.IssueEvent
	}
	var labels []labelEvent
	numbers := []int{o.Issue.Number}
	if o.PR != nil && o.PR.State == "open" && !o.PR.Merged {
		numbers = append(numbers, o.PR.Number)
	}
	// Covered PRs kept the hold in force even after closing.
	covered := hold.CoveredHoldPRs()
	for _, n := range covered {
		if !slices.Contains(numbers, n) {
			numbers = append(numbers, n)
		}
	}
	for _, n := range numbers {
		events, err := j.GitHub.IssueEvents(ctx, n)
		if github.IsNotFound(err) && slices.Contains(covered, n) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range events {
			if e.Label.Name == issue.LabelActionNeeded && e.CreatedAt.After(since) && (e.Event == "labeled" || e.Event == "unlabeled") {
				labels = append(labels, labelEvent{n, e})
			}
		}
	}
	slices.SortStableFunc(labels, func(a, b labelEvent) int { return a.event.CreatedAt.Compare(b.event.CreatedAt) })
	var end time.Time
	labeled := make(map[int]bool)
	for _, e := range labels {
		switch e.event.Event {
		case "labeled":
			if len(labeled) == 0 {
				start, end = e.event.CreatedAt, time.Time{}
			}
			labeled[e.item] = true
		case "unlabeled":
			if labeled[e.item] {
				delete(labeled, e.item)
				if len(labeled) == 0 {
					end = e.event.CreatedAt
				}
			}
		}
	}
	comments, err := j.RequirementComments(ctx, o.Issue.Number)
	if err != nil {
		return nil, err
	}
	var latest github.Comment
	var latestAt time.Time
	for _, c := range comments {
		at := c.UpdatedAt
		if at.Before(c.CreatedAt) {
			at = c.CreatedAt
		}
		if slices.Contains(j.Trusted(), c.User.Login) && !at.Before(start) &&
			(end.IsZero() || !at.After(end)) && at.After(latestAt) {
			latest, latestAt = c, at
		}
	}
	if latestAt.IsZero() {
		return nil, nil
	}
	return &ledger.RequirementReversal{Stop: decision.Stop, Comment: latest}, nil
}

// Link stages a pointer on each open PR for the issue.
// The issue notice URL is the persisted address and the stop key recovers
// the pointer after a lost POST.
func (j *Judgments) Link(ctx context.Context, o decide.Facts, doc issue.Document) error {
	if o.PR == nil || o.PR.State != "open" || o.Held() {
		return nil
	}
	pr := o.PR.Number
	var missing []issue.DisplayRecord[time.Time]
	for _, decision := range o.Ledger.RequirementDecisions() {
		for _, notice := range doc.Requirements {
			if notice.Value.Equal(decision.Stop) && notice.Display.URL != "" &&
				!slices.ContainsFunc(doc.PullRequests[pr].RequirementLinks, func(link issue.DisplayRecord[time.Time]) bool {
					return link.Value.Equal(decision.Stop)
				}) {
				missing = append(missing, notice)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return j.Publisher.Record(ctx, o.Issue.Number, func(d *issue.Document) {
		d.EditPR(pr, func(p *issue.PullRequestRecords) {
			for _, notice := range missing {
				issue.AddRecord(&p.RequirementLinks, notice.Value, pr, issue.KeyMarker(issue.KindRequirementLink, ledger.TimeKey(notice.Value)),
					fmt.Sprintf("See the [recorded requirement decision](%s) for this work.", notice.Display.URL))
			}
		})
	})
}
