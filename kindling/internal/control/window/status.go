package window

import (
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// Status is what the service reports of the spread review.
type Status struct {
	End                     string
	Changes, Deferred       int
	Gap                     bool
	Files                   map[spread.Class][2]int
	Coverage                *spread.CohortCost
	Qualifying              map[spread.Measure]int
	Measurements            []Measurement
	Omissions               Omissions
	Movement                []spread.Movement
	Review, Detail          string
	Answers                 []roles.SpreadAnswer
	Unfiled                 []string
	Decisions               []Decision
	Reviews, InexactReviews int
	ReviewSpend             float64
	Corrections             []Correction
}

// Decision is the standing answer about one key.
type Decision struct {
	Key spread.Key
	spread.Disposition
}

// ReadStatus reports the stored spread record, or nil before there is one.
func ReadStatus(store Store) *Status {
	doc, err := store.Load()
	if err != nil {
		return &Status{Detail: "spread record unavailable"}
	}
	if doc.Cursor == "" && len(doc.Corrections) == 0 {
		return nil
	}
	w := doc.Summaries[doc.Cursor]
	status := &Status{
		End:          doc.Cursor,
		Changes:      w.Settings.Window,
		Deferred:     w.Deferred,
		Gap:          w.Gap,
		Files:        w.Files,
		Coverage:     w.Coverage,
		Qualifying:   w.Qualifying,
		Measurements: w.Measurements,
		Omissions:    w.Omissions,
		Answers:      w.Answers,
		Movement:     w.Movement,
		Review:       "no findings",
	}
	if len(status.Measurements) == 0 {
		for _, signal := range w.Selected {
			status.Measurements = append(status.Measurements, Measurement{ID: ID(signal.Key), Signal: signal})
		}
	}
	if w.Attempt != nil {
		status.Review, status.Detail = w.Attempt.Outcome, Reason(w.Attempt.Detail)
	}
	if p := doc.Pending; p != nil && p.End == doc.Cursor {
		status.Review = "pending review"
		status.Detail = Reason(p.UndispatchedErr)
		if p.UndispatchedErr == "" && p.Attempt == nil && p.Interrupted != nil {
			status.Detail = Reason(p.Interrupted.Detail)
		}
		if p.Validated {
			status.Review, status.Answers = "pending filing", p.Answers
		}
	}
	for _, key := range slices.Sorted(maps.Keys(w.Unfiled)) {
		status.Unfiled = append(status.Unfiled, Reason(w.Unfiled[key]))
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Dispositions)) {
		d := doc.Dispositions[key]
		if d.Issue != 0 || d.Reason != "" {
			d.Reason = Reason(d.Reason)
			status.Decisions = append(status.Decisions, Decision{Key: d.Key, Disposition: d.Disposition})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Corrections)) {
		status.Corrections = append(status.Corrections, doc.Corrections[key])
	}
	addSpend := func(a *ledger.Attempt) {
		if a == nil || a.Started.IsZero() {
			return
		}
		status.Reviews++
		status.ReviewSpend += a.Cost
		if _, inexact := a.SpendCoverage(); inexact {
			status.InexactReviews++
		}
	}
	for _, key := range slices.Sorted(maps.Keys(doc.Summaries)) {
		addSpend(doc.Summaries[key].Attempt)
	}
	if p := doc.Pending; p != nil && doc.Summaries[p.End].Attempt == nil {
		if p.Attempt == nil {
			addSpend(p.Interrupted)
		} else {
			addSpend(p.Attempt)
		}
	}
	return status
}
