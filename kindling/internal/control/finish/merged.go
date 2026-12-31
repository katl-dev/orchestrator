package finish

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

// mergedFilingRefusal uses the ordinary hold path once. After its release a
// second refusal records the terminal outcome for this merged head, leaving
// the source open for manual resolution.
func (c *Completer) mergedFilingRefusal(ctx context.Context, o observe.Observation, r filing.Refusal) (*ledger.Statement, error) {
	if o.Ledger.ReleasedFilingHold(o.PR.Head.SHA) {
		return nil, c.Append(ctx, o.Issue.Number, ledger.Attempt{
			Role:    ledger.RoleKindling,
			Outcome: ledger.OutcomeFilingRefused,
			Head:    o.PR.Head.SHA,
			Started: time.Now(),
			Detail:  r.Error(),
		})
	}
	st := decide.FixedStatement(ledger.CauseDrafts, r.Error())
	return &st, nil
}

// Merged files the drafts of a merged pull request, then closes its issue,
// also when there is nothing to file. A design's drafts come from the design
// issue, which stays their source. On other issues, the author and review
// follow-ups are filed as one batch from the pull request. Each step finds its
// own earlier effect: filing finds the issues by key and the parents and
// links by reading GitHub, the closing comment is found by its marker, and a
// recorded completion ends filing for this merge. A statement returned is a hold
// the caller takes; the issue then stays open.
func (c *Completer) Merged(ctx context.Context, o observe.Observation) (*ledger.Statement, error) {
	n := o.Issue.Number
	source, drafts := o.PR.Number, o.MergedDrafts()
	note, what := fmt.Sprintf("_Filed by kindling from #%d, the pull request for #%d._", source, n), "The pull request"
	if o.Design() {
		source = n
		note, what = fmt.Sprintf("_Filed by kindling from the design of #%d._", n), "The design"
		// The designer drafts each task to a plan's standard.
		drafts = slices.Clone(drafts)
		for i := range drafts {
			drafts[i].NoPlan = true
		}
	}
	var hooks []filing.Hooks
	if slices.ContainsFunc(drafts, func(d issue.Draft) bool { return d.ReviewOrigin != nil }) {
		hooks = append(hooks, filing.Hooks{Verify: func(stood []filing.Standing) error {
			return c.Filer.RecordFollowUps(n, source, drafts, stood)
		}})
	}
	stood, err := c.Filer.File(ctx, source, n, note, drafts, hooks...)
	var r filing.Refusal
	if errors.As(err, &r) {
		return c.mergedFilingRefusal(ctx, o, r)
	} else if err != nil {
		return nil, err
	}

	// Record the squash evidence for the window, and bind spread answers
	// covered by existing work or duplicate drafts to their standing issues.
	var spreadCoverage []string
	if o.Spread.Merged != nil {
		if err := c.Store.Edit(n, func(doc *issue.Document) {
			spreadCoverage = o.Spread.Record(doc, o.PR.Number, source)
		}); err != nil {
			return nil, err
		}
	}

	if len(o.UnassignedDrafts) > 0 && !slices.ContainsFunc(o.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.Outcome == ledger.OutcomeReleased && a.Head == o.PR.Head.SHA
	}) {
		var facts strings.Builder
		fmt.Fprintf(&facts, "No recorded author wrote the merged head %s. These drafts may still need filing:\n", issue.ShortSHA(o.PR.Head.SHA))
		for _, d := range o.UnassignedDrafts {
			fmt.Fprintf(&facts, "\n- %s (key %s)", d.Title, d.Key)
		}
		st := decide.FixedStatement(ledger.CauseUnassignedDrafts, facts.String())
		return &st, nil
	}

	var b strings.Builder
	if len(stood) == 0 {
		fmt.Fprintf(&b, "%s merged in #%d and creates no issues.", what, o.PR.Number)
	} else {
		fmt.Fprintf(&b, "%s merged in #%d, and kindling filed the issues it creates:\n\n", what, o.PR.Number)
	}
	for i, st := range stood {
		fmt.Fprintf(&b, "- #%d %s", st.Issue.Number, issue.Neutralise(ledger.OneLine(st.Issue.Title, 200)))
		if st.Matched {
			fmt.Fprintf(&b, " (an existing issue stands for draft %q)", drafts[i].Key)
		}
		b.WriteString("\n")
	}
	for _, coverage := range spreadCoverage {
		fmt.Fprintf(&b, "\n%s", coverage)
	}
	for _, unfiled := range o.Spread.Unfiled {
		fmt.Fprintf(&b, "\n- Spread correction unfiled (%s).", unfiled)
	}
	if err := c.Publisher.Closing(ctx, n, b.String(), nil, &ledger.Completion{PR: o.PR.Number}); err != nil {
		return nil, err
	}
	c.Log.Info("closing merged issue", "issue", n, "pr", o.PR.Number, "drafts", len(stood))
	return nil, c.Publisher.CloseCompleted(ctx, n)
}
