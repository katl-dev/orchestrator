package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const journeyRunner = "journey-runner"

type journeyState string

const (
	journeyPending journeyState = "pending"
	journeyPassed  journeyState = "passed"
	journeyFailed  journeyState = "failed"
	journeyError   journeyState = "error"
)

type journeyRun struct {
	Generation int64            `json:"generation"`
	PR         int              `json:"pr"`
	Head       string           `json:"head"`
	Selection  journeySelection `json:"selection"`
	State      journeyState     `json:"state"`
}

func (run journeyRun) matches(attempt controlplane.AttemptRecord) bool {
	return attempt.Role == journeyRunner && attempt.Generation == run.Generation &&
		attempt.BriefPR == run.PR && attempt.StartHead == run.Head
}

func (item itemRecord) currentJourney(pr *PRFact) *journeyRun {
	for i, run := range slices.Backward(item.JourneyRuns) {
		if run.PR == pr.Number && run.Head == pr.Head && run.Selection.Generation == item.Journey.Generation {
			return &item.JourneyRuns[i]
		}
	}
	return nil
}

func (r reconciler) journeyItem(ctx context.Context, key controlplane.Key) (itemRecord, controlplane.Resource, error) {
	row, err := r.store.Get(ctx, key)
	var item itemRecord
	if err == nil {
		err = json.Unmarshal(row.Data, &item)
	}
	return item, row, err
}

func (r reconciler) stepJourney(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Journeys) error {
	if !item.JourneyRequired || item.Journey == nil || f.PR == nil || f.PR.Closed || f.PR.Merged ||
		len(cfg.Up) == 0 || r.budget == nil {
		return nil
	}
	// Reload the revision after advance's phase write.
	selection := item.Journey.Generation
	item, row, err := r.journeyItem(ctx, key)
	if err != nil {
		return err
	}
	if !item.JourneyRequired || item.Journey == nil || item.Journey.Generation != selection {
		r.store.Requeue(key)
		return nil
	}
	run := item.currentJourney(f.PR)
	if run != nil {
		switch run.State {
		case journeyPassed, journeyFailed:
			return nil
		case journeyPending:
			if slices.ContainsFunc(f.Attempts, run.matches) {
				return nil
			}
		}
	}
	errorsOnHead := 0
	for _, earlier := range item.JourneyRuns {
		if earlier.Head == f.PR.Head && earlier.State == journeyError {
			errorsOnHead++
		}
	}
	if errorsOnHead >= 3 {
		return nil
	}
	if run == nil || run.State != journeyPending {
		item.JourneyRuns = append(item.JourneyRuns, journeyRun{
			PR: f.PR.Number, Head: f.PR.Head, Selection: *item.Journey, State: journeyPending,
		})
		run = &item.JourneyRuns[len(item.JourneyRuns)-1]
	}
	spec := run.Selection.Spec
	profileRole := journeyRunner
	if spec.Mode == "exploratory" {
		profileRole = "journey-runner-exploratory"
	}
	profile, ok := r.budget.Choose(profileRole, 0, nil, "")
	if !ok {
		return nil
	}
	nodes, ok := spec.NodeCount()
	if !ok {
		return errors.New("invalid stored journey node count")
	}
	var brief strings.Builder
	if err := appendJourneySpec(&brief, spec); err != nil {
		return err
	}
	admitted, err := r.prWorkAdmitted(ctx, key, item.Issue, f.PR, run.Head)
	if err != nil || !admitted {
		return err
	}
	// The stored generation detects repeats. Keep it until an attempt has
	// consumed it, and save the intent before posting demand.
	run.Generation = max(run.Generation, nextGeneration(f.Attempts))
	if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
		return err
	}
	setup := target.UpSetup{Nodes: int(nodes), Config: spec.Config}
	return r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem: key.ID, Role: journeyRunner, Charged: []int{item.Issue},
			StartHead: run.Head, BriefPR: run.PR, BriefPRHead: run.Head,
			Profile: profile.String(), Rates: r.budget.Rates(profile),
		},
		Generation: run.Generation, Brief: brief.String(), JourneySetup: &setup,
		Slots: map[string]int{"agent": 1, "vm": setup.Nodes}, P0: f.P0,
	})
}

func (r reconciler) recordJourneyRuns(ctx context.Context, key controlplane.Key, attempts []controlplane.AttemptRecord) error {
	item, row, err := r.journeyItem(ctx, key)
	if err != nil {
		return err
	}
	changed := false
	for i := range item.JourneyRuns {
		run := &item.JourneyRuns[i]
		if run.State != journeyPending {
			continue
		}
		index := slices.IndexFunc(attempts, run.matches)
		if index < 0 || attempts[index].State == measures.StateOpen {
			continue
		}
		state, err := r.journeyResultState(ctx, *run, attempts[index])
		if err != nil {
			return err
		}
		run.State, changed = state, true
	}
	if changed {
		// Once a run leaves pending, later passes only settle its attempt.
		return r.saveItemProgress(ctx, key, &row, item)
	}
	return nil
}

func (r reconciler) journeyResultState(ctx context.Context, run journeyRun, attempt controlplane.AttemptRecord) (journeyState, error) {
	if attempt.Outcome != measures.OutcomeDone || attempt.EnvironmentError != "" {
		return journeyError, nil
	}
	calls, err := r.store.AttemptWorldCalls(ctx, attempt.ID)
	if err != nil {
		return "", err
	}
	kinds := make(map[int]string, len(calls))
	for _, call := range calls {
		kinds[int(call.Number)] = call.Kind
	}
	template, err := roles.Load(journeyRunner)
	if err != nil {
		return "", err
	}
	if err := template.ValidateStoredUnder(attempt.Result, roles.Context{CallKinds: kinds}); err != nil {
		return journeyError, nil
	}
	var report struct {
		Outcomes  []struct{ Expected, Status string }
		Surprises []json.RawMessage
	}
	expect := run.Selection.Spec.Expect
	if err := json.Unmarshal(attempt.Result, &report); err != nil || len(report.Outcomes) != len(expect) {
		return journeyError, nil
	}
	// Deliberate duplication: runner.disposeJourneyWorld applies the same
	// failure rule to keep the world. Share it when a third reader needs it.
	failed := len(report.Surprises) != 0
	for i, outcome := range report.Outcomes {
		if outcome.Expected != expect[i] {
			return journeyError, nil
		}
		failed = failed || outcome.Status != "pass"
	}
	if failed {
		return journeyFailed, nil
	}
	return journeyPassed, nil
}

func (r reconciler) settleJourneyRun(ctx context.Context, key controlplane.Key, attempt controlplane.AttemptRecord) error {
	item, _, err := r.journeyItem(ctx, key)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(item.JourneyRuns, func(run journeyRun) bool { return run.matches(attempt) })
	if i < 0 || item.JourneyRuns[i].State == journeyError && attempt.Outcome == measures.OutcomeDone {
		_, err = r.store.SettleFailed(ctx, attempt.ID)
	} else {
		_, err = r.store.SettleApplied(ctx, attempt.ID)
	}
	return err
}
