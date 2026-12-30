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
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
)

// Report files the follow-ups of a merged investigation report, records them,
// then closes the spike. A statement returned is a hold the caller takes; the
// spike then stays open.
func (c *Completer) Report(ctx context.Context, o observe.Observation) (*ledger.Statement, error) {
	inv, n := o.Investigation, o.Issue.Number
	dependants, err := c.GitHub.OpenDependants(ctx, n)
	if err != nil {
		return nil, err
	}

	areas := issue.AreaLabels(o.Issue)
	earlierReport := slices.ContainsFunc(o.Ledger.Attempts, func(a ledger.Attempt) bool {
		return a.Completion != nil && a.Completion.PR != 0
	})
	// Keep the first report's legacy keys so an interrupted filing can
	// finish across an upgrade. Later investigations own their own slugs.
	drafts := make([]issue.Draft, len(inv.Followups))
	for i, f := range inv.Followups {
		var blocks []int
		for _, d := range dependants {
			if !slices.Contains(inv.Dependants, d.Number) || slices.Contains(f.Blocks, d.Number) {
				blocks = append(blocks, d.Number)
			}
		}
		drafts[i] = issue.FollowupDraft(f, areas, blocks)
		if earlierReport {
			drafts[i].OriginKey = "investigation-" + ledger.TimeKey(inv.Started) + "-" + f.Key
		}
	}
	// Filing finds earlier issues by origin key, checks for existing links
	// before writing and reads each link back before returning.
	stood, err := c.Filer.File(ctx, n, n, fmt.Sprintf("_Filed by kindling from the report of spike #%d._", n), drafts)
	var r filing.Refusal
	if errors.As(err, &r) {
		st := decide.FixedStatement(ledger.CauseSpike, r.Error())
		return &st, nil
	}
	if err != nil {
		return nil, err
	}

	var body strings.Builder
	body.WriteString(publish.GroomClosingHeader(inv, o.PR.Number, c.Repo(), c.DefaultBranch()))
	var filed []int
	if len(stood) > 0 {
		body.WriteString("\nFollow-ups\n\n")
	}
	for i, st := range stood {
		filed = append(filed, st.Issue.Number)
		fmt.Fprintf(&body, "- #%d %s", st.Issue.Number, issue.Neutralise(drafts[i].Title))
		if st.Matched {
			body.WriteString(" (an existing issue stands for it)")
		}
		body.WriteByte('\n')
	}
	details := []string{fmt.Sprintf("filed %v", filed)}
	if len(dependants) > 0 {
		body.WriteString("\nDependants\n\n")
	}
	for _, d := range dependants {
		var blockers []int
		for i, st := range stood {
			if st.Issue.Number != d.Number && st.Issue.State == "open" && slices.Contains(drafts[i].Blocks, d.Number) && !slices.Contains(blockers, st.Issue.Number) {
				blockers = append(blockers, st.Issue.Number)
			}
		}
		wait := fmt.Sprintf("#%d waits on %s", d.Number, issue.NumberList(blockers))
		if len(blockers) == 0 {
			wait = fmt.Sprintf("#%d waits on no follow-up", d.Number)
		}
		details = append(details, wait)
		fmt.Fprintf(&body, "- %s\n", wait)
	}

	// The last ledger entry survives a retry after recording the verified filing.
	if last := o.Ledger.Last(); last == nil || last.Outcome != ledger.OutcomeGroomed {
		err := c.Append(ctx, n, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeGroomed, Filed: filed, Started: time.Now(), Detail: strings.Join(details, "; ")})
		if err != nil {
			return nil, err
		}
	}
	// The closing marker identifies the comment to update on a repeat.
	if err := c.Publisher.Closing(ctx, n, body.String(), nil, &ledger.Completion{PR: o.PR.Number}); err != nil {
		return nil, err
	}
	// Closing a closed issue changes nothing. Until this write the spike
	// still blocks its dependants, including those with new links.
	return nil, c.Publisher.CloseCompleted(ctx, n)
}
