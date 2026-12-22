package controlplane

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
)

// MergeCosts supplies the cost observations for the selected PRs. Merges
// includes their earlier merge boundaries. Coverage of dollars, attempts and
// check rounds is independent, and a PR with no ledger evidence is unknown.
func (s *Store) MergeCosts(ctx context.Context, merges []measures.MergedPR, selected []int) (map[int]spread.Cost, error) {
	costs := map[int]spread.Cost{}
	if len(selected) == 0 {
		return costs, nil
	}
	records, err := s.Attempts(ctx)
	if err != nil {
		return nil, err
	}
	input := measures.Records{MergedPRs: merges}
	byID := map[string]AttemptRecord{}
	for _, record := range records {
		if leaseKinds[record.Kind()].measured {
			input.Attempts = append(input.Attempts, record.Measure())
			byID[record.ID] = record
		}
	}
	attributed, err := measures.MergedShares(input)
	if err != nil {
		return nil, err
	}
	for _, pr := range selected {
		shares := attributed[pr]
		if len(shares) == 0 {
			continue
		}
		var cost spread.Cost
		fixes := 0
		dollarsKnown, fixesKnown := true, true
		for _, share := range shares {
			cost.RecordedDollars += share.Dollars
			if len(share.Inexact) != 0 {
				cost.InexactAttempts++
			}
			for _, reason := range share.Inexact {
				// Unstated retention is priced at the higher rate. Missing
				// usage or rates leave part of the spend unobserved.
				if reason != measures.ReasonRetention {
					dollarsKnown = false
				}
			}
			rounds, known, err := s.deliveryFixRounds(ctx, byID[share.AttemptID])
			if err != nil {
				return nil, err
			}
			fixes += rounds
			fixesKnown = fixesKnown && known
		}
		// Each PR belongs to one issue, and measures validates that an
		// attempt charges each issue at most once.
		cost.Attempts = new(len(shares))
		if dollarsKnown {
			cost.Dollars = new(cost.RecordedDollars)
		}
		if fixesKnown {
			cost.FixRounds = new(fixes)
		}
		costs[pr] = cost
	}
	return costs, nil
}

func (s *Store) deliveryFixRounds(ctx context.Context, record AttemptRecord) (int, bool, error) {
	if !record.WritesBranch || record.EnvironmentError != "" {
		return 0, true, nil
	}
	rounds, err := s.AttemptRoundFiles(ctx, record.ID)
	if err != nil {
		return 0, false, err
	}
	if len(rounds) == 0 {
		return 0, false, nil
	}
	// A later delivery round establishes that the preceding check led to
	// another turn. Repairs happen inside a round and replay keeps one copy
	// of each report. A hand-back can terminate a round without a check.
	var result struct{ Status string }
	_ = json.Unmarshal(record.Result, &result)
	handedBack := false
	for i := 1; i <= len(rounds); i++ {
		files := rounds[int64(i)]
		if report, ok := files[apitransport.CheckReportName]; ok && strings.TrimSpace(string(report)) != "" {
			continue
		}
		if _, ok := files[apitransport.CheckReportName]; ok || i != len(rounds) || result.Status != "handed_back" || len(files) == 0 {
			return 0, false, nil
		}
		handedBack = true
	}
	// A terminal check's report establishes the last round. An interrupted
	// attempt can have started another turn without uploading its report.
	// A model result without a check may also have ended such a turn.
	fixes := max(0, len(rounds)-1)
	if record.State == measures.StateOpen || record.State == measures.StateExpired {
		return fixes, false, nil
	}
	if record.Outcome == measures.OutcomeDone {
		switch result.Status {
		case "met":
			return len(rounds), true, nil
		case "handed_back":
			return fixes, handedBack, nil
		case "done":
			return fixes, true, nil
		}
	}
	if record.Need == measures.NeedNoProgress || record.Need == measures.NeedRoundLimit {
		return fixes, !handedBack, nil
	}
	// A valid model stop ended a round before its mechanical check.
	if record.Outcome == measures.OutcomeStopped && result.Status == "stopped" {
		return len(rounds), true, nil
	}
	return fixes, false, nil
}
