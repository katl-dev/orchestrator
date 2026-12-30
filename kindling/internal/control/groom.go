package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func grooming(o observed) action {
	inv := o.investigation
	if inv.Answer == "inconclusive" && len(inv.Followups) == 0 {
		reason := fmt.Sprintf("The report merged in #%d is inconclusive and names no follow-up, so nothing would hold the dependants back.", o.PR.Number)
		return escalation(ledger.CauseSpike, reason, reason)
	}
	return action{kind: actGroom, reason: fmt.Sprintf("spike report merged in #%d: filing %d follow-ups", o.PR.Number, len(inv.Followups))}
}

func (s *Kindling) OpenDependants(ctx context.Context, n int) ([]github.Issue, error) {
	all, err := s.gh.Blocking(ctx, n)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(i github.Issue) bool {
		return i.State != "open" || i.PullRequest != nil || !strings.EqualFold(s.gh.RepositoryOf(i), s.config().Repo)
	}), nil
}

func (s *Kindling) groom(ctx context.Context, o observed, hold func(ledger.Statement) error) error {
	inv, n := o.investigation, o.Issue.Number
	dependants, err := s.OpenDependants(ctx, n)
	if err != nil {
		return err
	}

	areas := areaLabels(o.Issue)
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
	stood, err := s.filer.File(ctx, n, n, fmt.Sprintf("_Filed by kindling from the report of spike #%d._", n), drafts)
	var r filing.Refusal
	if errors.As(err, &r) {
		return hold(fixedStatement(ledger.CauseSpike, r.Error()))
	}
	if err != nil {
		return err
	}

	var body strings.Builder
	body.WriteString(groomClosingHeader(inv, o.PR.Number, s.config().Repo, s.defaultBranch))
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
		wait := fmt.Sprintf("#%d waits on %s", d.Number, issueRefs(blockers))
		if len(blockers) == 0 {
			wait = fmt.Sprintf("#%d waits on no follow-up", d.Number)
		}
		details = append(details, wait)
		fmt.Fprintf(&body, "- %s\n", wait)
	}

	// The last ledger entry survives a retry after recording the verified filing.
	if last := o.Ledger.Last(); last == nil || last.Outcome != ledger.OutcomeGroomed {
		err := s.appendAttempt(ctx, nil, n, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeGroomed, Filed: filed, Started: time.Now(), Detail: strings.Join(details, "; ")})
		if err != nil {
			return err
		}
	}
	// The closing marker identifies the comment to update on a repeat.
	if err := s.publishClosing(ctx, n, body.String(), nil, &ledger.Completion{PR: o.PR.Number}); err != nil {
		return err
	}
	// Closing a closed issue changes nothing. Until this write the spike
	// still blocks its dependants, including those with new links.
	return s.closeCompletedIssue(ctx, n)
}

func groomClosingHeader(inv *ledger.Attempt, pr int, repo, branch string) string {
	var body strings.Builder
	fmt.Fprintf(&body, "**Investigation %s.** %s\n\n", inv.Answer, issue.Neutralise(inv.Detail))
	if inv.Answer == "inconclusive" {
		body.WriteString("The question stayed open.\n\n")
	}
	fmt.Fprintf(&body, "[Report](https://github.com/%s/blob/%s/%s) merged in #%d.\n", repo, branch, inv.Report, pr)
	return body.String()
}
