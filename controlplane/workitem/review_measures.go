package workitem

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type reviewCorpus interface {
	Snapshot(context.Context) (map[int]github.Issue, map[int]github.PR, error)
}

// ReviewMeasures supplies the review loop with recorded reviews and cached GitHub facts.
func ReviewMeasures(store *controlplane.Store, source reviewCorpus) func(context.Context) (measures.ReviewRecords, error) {
	return func(ctx context.Context) (measures.ReviewRecords, error) {
		var records measures.ReviewRecords
		cfg, _, configured := store.Target()
		if !configured {
			return records, nil
		}
		issueSnapshots, prs, err := source.Snapshot(ctx)
		if err != nil {
			return records, err
		}
		keys, err := store.List(ctx, controlplane.Review)
		if err != nil {
			return records, err
		}
		recorded, err := reviewRecordTimes(ctx, store)
		if err != nil {
			return records, err
		}
		reviewsByItem := map[string][]Review{}
		for _, key := range keys {
			row, err := loadReview(ctx, store, key)
			if err != nil {
				return records, err
			}
			reviewsByItem[row.WorkItem] = append(reviewsByItem[row.WorkItem], row.Review)
		}
		// The attempt records referenced by every Review already exist when that Review is written.
		attempts, err := store.Attempts(ctx)
		if err != nil {
			return records, err
		}
		holds, err := decisions.ListHolds(ctx, store)
		if err != nil {
			return records, err
		}
		attemptsByItem := map[string][]controlplane.AttemptRecord{}
		attemptsByID := map[string]controlplane.AttemptRecord{}
		for _, attempt := range attempts {
			attemptsByItem[attempt.WorkItem] = append(attemptsByItem[attempt.WorkItem], attempt)
			attemptsByID[attempt.ID] = attempt
		}
		holdsByIssue := map[int]map[string]bool{}
		for _, hold := range holds {
			if hold.Category == decisions.HoldStop {
				if holdsByIssue[hold.Number] == nil {
					holdsByIssue[hold.Number] = map[string]bool{}
				}
				holdsByIssue[hold.Number][hold.Cause] = true
			}
		}

		mergedRows := map[int][]Review{}
		for _, id := range slices.Sorted(maps.Keys(reviewsByItem)) {
			rows := reviewsByItem[id]
			key := controlplane.Key{Kind: controlplane.WorkItem, ID: id}
			row, err := store.Get(ctx, key)
			if err != nil {
				return records, err
			}
			var item itemRecord
			if err := json.Unmarshal(row.Data, &item); err != nil {
				return records, fmt.Errorf("decode WorkItem %s: %w", id, err)
			}
			f := Facts{Plans: item.Plans, Attempts: attemptsByItem[id], ReviewRounds: cfg.Work.ReviewRounds, triageDecisions: item.TriageDecisions}
			f.setReviews(rows)
			sequences, err := reviewSequences(f, item.Issue, prs, attemptsByID, holdsByIssue[item.Issue])
			if err != nil {
				return records, err
			}
			records.Sequences = append(records.Sequences, sequences...)
			for _, rv := range rows {
				pr := prs[rv.PR]
				at := recorded[reviewKey(key, rv.Generation).ID]
				if reviewPREnd(pr) == measures.ReviewMerged && reviewRecordedByMerge(at, pr.MergedAt) {
					mergedRows[rv.PR] = append(mergedRows[rv.PR], rv)
				}
			}
		}
		for _, number := range slices.Sorted(maps.Keys(mergedRows)) {
			pr := prs[number]
			approval, err := mergedReview(pr, mergedRows[number])
			if err != nil {
				return records, err
			}
			if approval.Risky && approval.Verdict == review.Approve {
				records.RiskyMerges = append(records.RiskyMerges, measures.RiskyMerge{
					PR:             number,
					Merged:         pr.MergedAt,
					ReviewProfiles: reviewProfiles(approval, attemptsByID),
				})
			}
		}
		for _, issue := range issueSnapshots {
			if !cfg.Labels.Read(slices.Collect(maps.Keys(issue.Labels)), issue.Type).Defect {
				continue
			}
			if pr := issues.IntroducedBy(issue.Body); pr != 0 {
				records.Bugs = append(records.Bugs, measures.ReviewBug{Issue: issue.Number, PR: pr, Created: issue.CreatedAt})
			}
		}
		return records, nil
	}
}

func reviewRecordedByMerge(recorded, merged time.Time) bool {
	if recorded.IsZero() || merged.IsZero() {
		return false
	}
	if merged.Nanosecond() == 0 {
		// GitHub's whole-second timestamp cannot order events within that second.
		recorded = recorded.Truncate(time.Second)
	}
	return !recorded.After(merged)
}

// A review can be recorded after a manual merge. Its first phase event
// commits with the verdict, including for approvals supplied by a re-check.
func reviewRecordTimes(ctx context.Context, store *controlplane.Store) (map[string]time.Time, error) {
	events, err := store.EventsAfter(ctx, controlplane.Review, "", 0, 0)
	if err != nil {
		return nil, err
	}
	recorded := make(map[string]time.Time, len(events))
	for _, event := range events {
		if event.From == "" {
			recorded[event.ResourceID] = event.RecordedAt
		}
	}
	return recorded, nil
}

type reviewSequenceKey struct {
	pr   int
	plan int64
}

func reviewSequences(f Facts, issue int, prs map[int]github.PR, attempts map[string]controlplane.AttemptRecord, holds map[string]bool) ([]measures.ReviewSequence, error) {
	slices.SortFunc(f.Reviews, func(a, b Review) int { return cmp.Compare(a.Generation, b.Generation) })
	var sequences []measures.ReviewSequence
	index := map[reviewSequenceKey]int{}
	last := map[int]int{}
	for _, rv := range f.Reviews {
		if rv.PR == 0 {
			continue
		}
		plan := latestPlan(f.before(rv.Generation).Plans).Generation
		key := reviewSequenceKey{rv.PR, plan}
		i, exists := index[key]
		if !exists {
			i = len(sequences)
			index[key], last[rv.PR] = i, i
			sequences = append(sequences, measures.ReviewSequence{Issue: issue, PR: rv.PR, Plan: plan})
		}
		sequence := &sequences[i]
		sequence.Rounds = append(sequence.Rounds, measureRound(rv, attempts))
		if sequence.End != "" {
			continue
		}
		switch rv.Verdict {
		case review.Design:
			sequence.End = measures.ReviewDesign
		case review.Changes:
			history := f.before(rv.Generation + 1)
			history.Spike = rv.Spike
			if _, reached := history.reviewLimitReached(plan); reached {
				sequence.End = measures.ReviewRoundLimit
			}
		}
		if sequence.End != "" {
			triage, err := reviewTriage(f, rv, holds)
			if err != nil {
				return nil, fmt.Errorf("read triage after review %d of PR #%d: %w", rv.Generation, rv.PR, err)
			}
			sequence.Triage = triage
		}
	}
	for pr, i := range last {
		if sequences[i].End == "" {
			sequences[i].End = reviewPREnd(prs[pr])
		}
	}
	return sequences, nil
}

func reviewPREnd(pr github.PR) measures.ReviewEnd {
	switch {
	case pr.Merged || pr.State == "MERGED":
		return measures.ReviewMerged
	case pr.State == "CLOSED":
		return measures.ReviewClosed
	default:
		return ""
	}
}

func reviewTriage(f Facts, rv Review, holds map[string]bool) (string, error) {
	if holds[(workStop{review: rv}).cause()] {
		return "action-needed", nil
	}
	var next int64
	outcome := "pending"
	for _, plan := range f.Plans {
		if plan.Generation > rv.Generation && (next == 0 || plan.Generation < next) {
			next, outcome = plan.Generation, "plan"
		}
	}
	var decision *triageDecision
	for i := range f.triageDecisions {
		d := &f.triageDecisions[i]
		if d.Generation > rv.Generation && (next == 0 || d.Generation < next) {
			next, decision = d.Generation, d
		}
	}
	if decision != nil {
		var result triageResult
		if err := json.Unmarshal(decision.Result, &result); err != nil {
			return "", err
		}
		return result.Action, nil
	}
	return outcome, nil
}

func reviewProfiles(rv Review, attempts map[string]controlplane.AttemptRecord) measures.ReviewProfiles {
	return measures.ReviewProfiles{Finder: attempts[rv.Reviewer].Profile, Checker: attempts[rv.Checker].Profile}
}

func measureRound(rv Review, attempts map[string]controlplane.AttemptRecord) measures.ReviewRound {
	round := measures.ReviewRound{
		Generation:     rv.Generation,
		Role:           attempts[rv.Reviewer].Role,
		ReviewProfiles: reviewProfiles(rv, attempts),
	}
	if rv.Findings != nil {
		round.Findings = make([]measures.ReviewFinding, 0, len(rv.Findings))
	}
	for _, finding := range rv.Findings {
		record := measures.ReviewFinding{
			Reported:            finding.Reported.facts(),
			Holds:               finding.Holds,
			ReportedDisposition: finding.ReportedDisposition,
			CheckedDisposition:  finding.CheckedDisposition,
		}
		if checked := finding.Checked; checked != nil {
			record.Checked = &review.Check{
				Origin:      checked.Origin,
				Trigger:     checked.Trigger,
				Consequence: checked.Consequence,
				Confirmed:   siteLocations(checked.Confirmed),
			}
		}
		round.Findings = append(round.Findings, record)
	}
	return round
}
