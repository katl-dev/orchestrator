package window

import (
	"context"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
)

// historyGit runs Git in the mirror, for reading the default branch's history.
func (r *Controller) historyGit(ctx context.Context) func(...string) ([]byte, error) {
	return func(args ...string) ([]byte, error) {
		command, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return r.mirror.GitOutput(command, r.mirror.Mirror(), "", nil, args...)
	}
}

// measureHistory measures the window ending at end under settings and paths.
func (r *Controller) measureHistory(ctx context.Context, end string, settings spread.Settings, paths config.Architecture) (spread.Window, error) {
	// Attribute costs to every pinned step, including those whose shared
	// spread classification leaves no edits. Read all pages, including PRs
	// older than the window that claimed an earlier portion of a reopened
	// issue's ledger.
	prs, err := r.tracker.MergedPRs(ctx)
	if err != nil {
		return spread.Window{}, err
	}
	return r.measureHistoryWithPRs(ctx, end, settings, paths, prs)
}

func (r *Controller) measureHistoryWithPRs(ctx context.Context, end string, settings spread.Settings, paths config.Architecture, prs []github.PR) (spread.Window, error) {
	changes, err := spread.ReadWindow(r.historyGit(ctx), end, settings.Window, paths.Classify)
	if err != nil {
		return spread.Window{}, err
	}
	if err := attributeHistory(changes, prs, r.branch(), r.repo, r.records); err != nil {
		return spread.Window{}, err
	}
	return spread.MeasureWindow(changes, settings)
}

type mergeBoundary struct {
	pr    github.PR
	issue int
}

func attributeHistory(changes []spread.Change, prs []github.PR, branch, repo string, st records) error {
	byCommit := map[string]mergeBoundary{}
	var mergedPRs []measures.MergedPR
	for _, pr := range prs {
		if pr.MergedAt == nil {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, *pr.MergedAt)
		if err != nil {
			return fmt.Errorf("PR %d merge time: %w", pr.Number, err)
		}
		number, _ := issue.PRIssue(pr, repo)
		m := mergeBoundary{pr: pr, issue: number}
		if pr.Base.Ref == branch && pr.MergeCommitSHA != "" {
			byCommit[pr.MergeCommitSHA] = m
		}
		if number > 0 {
			mergedPRs = append(mergedPRs, measures.MergedPR{Number: pr.Number, Issue: number, Merged: at})
		}
	}
	merges := measures.MergesByIssue(mergedPRs)
	type historyAttribution struct {
		ledger ledger.Ledger
		merges map[int]issue.SpreadMerge
	}
	byIssue := map[int]historyAttribution{}
	for i := range changes {
		change := &changes[i]
		m, ok := byCommit[change.Commit]
		if !ok {
			continue
		}
		change.PR = m.pr.Number
		if m.issue == 0 {
			continue
		}
		attribution, ok := byIssue[m.issue]
		if !ok {
			doc, err := st.Load(m.issue)
			if err != nil {
				return err
			}
			attribution = historyAttribution{ledger: doc.Ledger, merges: doc.SpreadMerges}
			byIssue[m.issue] = attribution
		}
		if record := attribution.merges[change.PR]; record.Revision == change.Commit {
			change.Decisions = record.Decisions
		}
		change.Cost = mergeCost(attribution.ledger, func(started time.Time) bool {
			pr, ok := measures.MergeFor(started, merges[m.issue])
			return ok && pr.Number == m.pr.Number
		})
	}
	return nil
}

func mergeCost(history ledger.Ledger, assigned func(started time.Time) bool) spread.Cost {
	var result spread.Cost
	attempts, fixes := 0, 0
	costKnown, fixesKnown := true, true
	seen := map[time.Time]bool{}
	for _, a := range history.Attempts {
		class := a.Class()
		if a.Started.IsZero() || !assigned(a.Started) ||
			class.Is(ledger.KindKindling) || a.FailedPreparation() {
			continue
		}
		if seen[a.Started.UTC()] {
			continue
		}
		seen[a.Started.UTC()] = true
		attempts++
		result.RecordedDollars += a.Cost
		unknown, inexact := a.SpendCoverage()
		if inexact {
			result.InexactAttempts++
		}
		costKnown = costKnown && !unknown
		// Only delivery attempts use the check loop. Closure assessments use
		// the designer role but are read-only judgments.
		if !class.Is(ledger.KindClosureAttempt) && ledger.Writes(a.Role) {
			if a.FixRounds != nil {
				fixes += *a.FixRounds
			} else if a.Rounds != 1 {
				fixesKnown = false
			}
		}
	}
	// A branch name without a ledger observation provides no attribution.
	if attempts == 0 {
		return result
	}
	result.Attempts = new(attempts)
	if costKnown {
		result.Dollars = new(result.RecordedDollars)
	}
	if fixesKnown {
		result.FixRounds = new(fixes)
	}
	return result
}
