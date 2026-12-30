package control

import (
	"context"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Measures describes the work on issues seen to merge during this process.
type Measures struct {
	Merged                    int
	Cost                      float64
	ReachedCheck, PassedFirst int
	Rounds                    int
	FreshStarts               int
}

func measure(ledgers map[int]ledger.Ledger) Measures {
	m := Measures{Merged: len(ledgers)}
	for _, l := range ledgers {
		m.Cost += l.TotalSpend()
		for _, a := range l.Attempts {
			if !a.Class().Is(ledger.KindAuthor) || a.Role != config.RoleImplementer {
				continue
			}
			switch a.Outcome {
			case ledger.OutcomeDone, ledger.OutcomeChecksFailed, ledger.OutcomeNoProgress:
				m.ReachedCheck++
			}
			if a.Outcome == ledger.OutcomeDone && a.Rounds == 1 {
				m.PassedFirst++
			}
			m.Rounds += a.Rounds
			if !a.Resumed {
				m.FreshStarts++
			}
		}
	}
	return m
}

// measureHistory reads a pinned window from the existing workspace mirror.
// The caller owns scheduling and retries. No process-lifetime totals are used.
func (s *Kindling) measureHistory(ctx context.Context, end string) (spread.Window, error) {
	cfg := s.config()
	return s.MeasurePinnedHistory(ctx, end, cfg.Spread, cfg.Architecture)
}

// HistoryGit runs Git in the mirror, for reading the default branch's history.
func (s *Kindling) HistoryGit(ctx context.Context) func(...string) ([]byte, error) {
	return func(args ...string) ([]byte, error) {
		command, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return s.ws.GitOutput(command, s.ws.Mirror(), "", nil, args...)
	}
}

// MeasurePinnedHistory measures the window ending at end under settings and
// paths.
func (s *Kindling) MeasurePinnedHistory(ctx context.Context, end string, settings spread.Settings, paths config.Architecture) (spread.Window, error) {
	// Attribute costs to every pinned step, including those whose shared
	// spread classification leaves no edits. Read all pages, including PRs
	// older than the window that claimed an earlier portion of a reopened
	// issue's ledger.
	prs, err := s.gh.MergedPRs(ctx)
	if err != nil {
		return spread.Window{}, err
	}
	return s.measureHistoryWithPRs(ctx, end, settings, paths, prs)
}

func (s *Kindling) measureHistoryWithPRs(ctx context.Context, end string, settings spread.Settings, paths config.Architecture, prs []github.PR) (spread.Window, error) {
	changes, err := spread.ReadWindow(s.HistoryGit(ctx), end, settings.Window, paths.Classify)
	if err != nil {
		return spread.Window{}, err
	}
	if err := attributeHistory(changes, prs, s.defaultBranch, s.gh.Repo, s.store); err != nil {
		return spread.Window{}, err
	}
	return spread.MeasureWindow(changes, settings)
}

type mergeBoundary struct {
	pr    github.PR
	issue int
}

func spendCoverage(a ledger.Attempt) (unknown, inexact bool) {
	unknown = a.Outcome == ledger.OutcomeAbandoned || (a.Cost == 0 && len(a.Usage) == 0) || a.CostIncomplete
	inexact = unknown || a.CostUnverified
	for _, usage := range a.Usage {
		inexact = inexact || usage.FallbackModel != ""
	}
	return unknown, inexact
}

func attributeHistory(changes []spread.Change, prs []github.PR, branch, repo string, st *store.Store) error {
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
		number, _ := prIssue(pr, repo)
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
		unknown, inexact := spendCoverage(a)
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
