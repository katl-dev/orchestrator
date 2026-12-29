// Package washup builds a release or interval washup record from the store.
package washup

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/roles"
)

// Record holds the window and its sections in the order used by the washup.
type Record struct {
	start, end time.Time
	sections   []section
}

type section interface {
	collect(inputs)
	render(summary)
}

type item struct {
	number    int
	milestone github.Milestone
}

type evidence struct {
	item
	id string
}

type attemptInput struct {
	evidence
	record controlplane.AttemptRecord
}

type activity[T any] struct {
	evidence
	view   T
	events []controlplane.Event
}

type inputs struct {
	end        time.Time
	milestones map[int]github.Milestone
	cap        func(int) (float64, bool)
	attempts   []attemptInput
	decisions  []activity[decisions.DecisionView]
	holds      []activity[decisions.HoldView]
}

func (in inputs) item(number int) item {
	return item{number: number, milestone: in.milestones[number]}
}

// Build collects attempts granted or ended in [start, end), and Decisions and
// holds with any event in that window. It uses the current stored facts for
// those records and bounds open waits at end.
func Build(ctx context.Context, store *controlplane.Store, milestones map[int]github.Milestone, cap func(issue int) (float64, bool), start, end time.Time) (Record, error) {
	in := inputs{end: end, milestones: milestones, cap: cap}
	inside := func(at time.Time) bool {
		return !at.IsZero() && !at.Before(start) && at.Before(end)
	}
	attempts, err := store.Attempts(ctx)
	if err != nil {
		return Record{}, err
	}
	for _, a := range attempts {
		if !inside(a.Granted) && !inside(a.Ended) {
			continue
		}
		if a.Kind() == controlplane.KindSpread {
			continue // A mechanical read belongs to no issue and spends nothing.
		}
		workItem := a.WorkItem
		if (a.Role == roles.DecisionRole || a.Role == roles.ArchitectureRole) && len(a.Charged) != 0 {
			// Count the lease once. Spend is still apportioned across Charged.
			// A window judgment is charged to the control issue.
			workItem = strconv.Itoa(a.Charged[0])
		}
		number, err := strconv.Atoi(workItem)
		if err != nil || number <= 0 {
			return Record{}, fmt.Errorf("attempt %q has invalid issue WorkItem %q", a.ID, a.WorkItem)
		}
		in.attempts = append(in.attempts, attemptInput{
			evidence: evidence{item: in.item(number), id: a.ID}, record: a,
		})
	}

	questions, err := decisions.ListDecisions(ctx, store)
	if err != nil {
		return Record{}, err
	}
	holds, err := decisions.ListHolds(ctx, store)
	if err != nil {
		return Record{}, err
	}
	events, err := store.EventsAfter(ctx, controlplane.Decision, "", 0, 0)
	if err != nil {
		return Record{}, err
	}
	history := make(map[string][]controlplane.Event)
	for _, event := range events {
		history[event.ResourceID] = append(history[event.ResourceID], event)
	}
	activeHistory := func(id string) []controlplane.Event {
		events := history[id]
		if !slices.ContainsFunc(events, func(event controlplane.Event) bool { return inside(event.RecordedAt) }) {
			return nil
		}
		return events
	}
	for _, q := range questions {
		if events := activeHistory(q.ID); events != nil {
			in.decisions = append(in.decisions, activity[decisions.DecisionView]{
				evidence: evidence{item: in.item(q.Target), id: q.ID}, view: q, events: events,
			})
		}
	}
	for _, h := range holds {
		if events := activeHistory(h.ID); events != nil {
			in.holds = append(in.holds, activity[decisions.HoldView]{
				evidence: evidence{item: in.item(h.Number), id: h.ID}, view: h, events: events,
			})
		}
	}

	escalations := &escalationSection{}
	record := Record{start: start, end: end, sections: []section{
		&attemptSection{}, escalations, &decisionSection{}, &spendSection{}, &waitSection{escalations: escalations},
	}}
	for _, section := range record.sections {
		section.collect(in)
	}
	return record, nil
}
