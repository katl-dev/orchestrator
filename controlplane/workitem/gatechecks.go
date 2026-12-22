package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/target"
)

const (
	gateCheckPending  = "pending"
	gateCheckWatching = "watching"
)

// The item owns the evidence and the work of publishing it. Items sharing a
// commit use the same GitHub publication and checkpoint.
type gateCheck struct {
	PR        int    `json:"pr"`
	AttemptID string `json:"attempt_id,omitempty"`
	gateCheckRow
}

type gatePublication struct {
	AttemptID string             `json:"attempt_id"`
	Intent    github.KeyedCreate `json:"intent"`
	gateCheckRow
}

type gateCheckRow struct {
	key      controlplane.Key
	revision int64
	phase    string
}

func (row *gateCheckRow) load(ctx context.Context, store *controlplane.Store, key controlplane.Key, data any) error {
	snapshot, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	*row = gateCheckRow{key: key, revision: snapshot.Revision, phase: snapshot.Phase}
	if snapshot.Revision != 0 {
		return json.Unmarshal(snapshot.Data, data)
	}
	return nil
}

func (row *gateCheckRow) write(ctx context.Context, store *controlplane.Store, phase string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// The revision fences concurrent writes and an identical snapshot is a no-op.
	changed, err := store.Write(ctx, row.key, controlplane.Change{
		ExpectedRevision: row.revision, Phase: phase, Data: data, Cause: "track gate check publication",
	})
	if changed {
		row.revision++
		row.phase = phase
	}
	return err
}

func (r reconciler) loadGateCheck(ctx context.Context, item controlplane.Key, head, name string) (gateCheck, error) {
	var check gateCheck
	key := controlplane.GateCheckKey(item, head, name)
	err := check.load(ctx, r.store, key, &check)
	return check, err
}

func (check *gateCheck) save(ctx context.Context, store *controlplane.Store, phase string) error {
	return check.write(ctx, store, phase, check)
}

func (r reconciler) loadGatePublication(ctx context.Context, head, name string) (gatePublication, error) {
	var publication gatePublication
	key := controlplane.GatePublicationKey(head, name)
	err := publication.load(ctx, r.store, key, &publication)
	return publication, err
}

func (r reconciler) keepGateCheck(ctx context.Context, check gateCheck, pr int, head, name, attemptID string, current bool) (github.Progress, error) {
	if check.PR != pr || check.AttemptID != attemptID {
		check.PR, check.AttemptID = pr, attemptID
		if err := check.save(ctx, r.store, gateCheckPending); err != nil {
			return github.Progress{}, err
		}
	}
	return r.publishGateCheck(ctx, check, head, name, current, true)
}

// Maintain persisted writes independently of gate selection and runner
// availability. Only stray watching ends when the PR leaves the head.
func (r reconciler) maintainGateChecks(ctx context.Context, item controlplane.Key, pr *PRFact) (time.Duration, error) {
	keys, err := r.store.ActiveGateChecks(ctx, item)
	if err != nil || len(keys) == 0 {
		return 0, err
	}
	wait := interval
	for _, key := range keys {
		keyItem, head, name, ok := controlplane.SplitGateCheckKey(key)
		if !ok || keyItem.ID != item.ID {
			continue
		}
		check, err := r.loadGateCheck(ctx, item, head, name)
		if err != nil {
			return 0, err
		}
		if pr != nil && pr.Number == check.PR {
			app, err := r.repo.AppAccountID(ctx)
			if err != nil {
				return 0, err
			}
			if pr.AuthorID != app {
				// Retire a pending publication on a PR the App did not open.
				if err := check.save(ctx, r.store, ""); err != nil {
					return 0, err
				}
				continue
			}
		}
		current := pr != nil && pr.Number == check.PR && pr.Head == head && !pr.Closed && !pr.Merged
		if check.phase == gateCheckWatching && !current {
			if err := check.save(ctx, r.store, ""); err != nil {
				return 0, err
			}
			continue
		}
		progress, err := r.publishGateCheck(ctx, check, head, name, current, check.phase == gateCheckPending)
		if err != nil {
			return 0, err
		}
		if progress.After > 0 {
			wait = min(wait, progress.After)
		}
	}
	return wait, nil
}

func (r reconciler) publishGateCheck(ctx context.Context, check gateCheck, head, name string, current, offerEvidence bool) (github.Progress, error) {
	publication, err := r.loadGatePublication(ctx, head, name)
	if err != nil {
		return github.Progress{}, err
	}
	now := r.now()
	if check.phase == gateCheckWatching && now.Before(publication.Intent.NextAt) {
		return github.Progress{Done: true, After: publication.Intent.NextAt.Sub(now)}, nil
	}
	cfg, _, _ := r.store.Target()
	gate := cfg.Gates[name]
	attempt, err := r.gateCheckAttempt(ctx, check, publication, head, gate, offerEvidence)
	if err != nil {
		return github.Progress{}, err
	}
	carried, err := r.carriedGateHeads(ctx, head, name, gate, attempt.ID)
	if err != nil {
		return github.Progress{}, err
	}
	state, err := gateCheckState(head, attempt, carried)
	if err != nil {
		return github.Progress{}, err
	}
	save := func(ctx context.Context) error { return publication.write(ctx, r.store, "", &publication) }
	if publication.AttemptID != attempt.ID {
		publication.AttemptID = attempt.ID
		if err := save(ctx); err != nil {
			return github.Progress{}, err
		}
	}
	// Every writer uses the same checkpoint. KeepCheck observes head/name after
	// a lost create response and only sets check runs carrying that key.
	progress, err := r.repo.KeepCheck(ctx, now, &publication.Intent, github.NewCheck(head, name, state), save)
	if err != nil || !progress.Done {
		return progress, err
	}
	phase := ""
	if current && progress.After > 0 {
		phase = gateCheckWatching
	} else {
		progress.After = 0
	}
	if check.phase != phase {
		return progress, check.save(ctx, r.store, phase)
	}
	return progress, nil
}

func (r reconciler) gateCheckAttempt(ctx context.Context, check gateCheck, publication gatePublication, head string, gate target.Gate, offerEvidence bool) (controlplane.AttemptRecord, error) {
	if publication.AttemptID == "" {
		return r.store.Attempt(ctx, check.AttemptID)
	}
	published, err := r.store.Attempt(ctx, publication.AttemptID)
	if err != nil || !offerEvidence || published.ID == check.AttemptID {
		return published, err
	}
	candidate, err := r.store.Attempt(ctx, check.AttemptID)
	if err != nil {
		return controlplane.AttemptRecord{}, err
	}
	// Prefer evidence for the definition in force. When distinct items
	// disagree under that definition, a failure wins over a success.
	// A direct pass takes precedence over a carried pass so its report is shown.
	candidateGate, _ := candidate.Gate()
	publishedGate, _ := published.Gate()
	candidateCurrent := sameGate(candidateGate.Definition, gate)
	publishedCurrent := sameGate(publishedGate.Definition, gate)
	if candidateCurrent != publishedCurrent {
		if candidateCurrent {
			return candidate, nil
		}
		return published, nil
	}
	if candidate.WorkItem == published.WorkItem || candidate.GateResult.Status != "pass" && published.GateResult.Status == "pass" {
		return candidate, nil
	}
	if candidateCurrent && candidate.GateResult.Status == "pass" && published.GateResult.Status == "pass" &&
		candidate.StartHead == head && published.StartHead != head {
		return candidate, nil
	}
	return published, nil
}

// Each item owns its evidence. Collect it afresh, so any item publishing the
// shared check names all the current carried passes in a stable order.
func (r reconciler) carriedGateHeads(ctx context.Context, head, name string, gate target.Gate, publisherID string) ([]string, error) {
	keys, err := r.store.GateChecksOn(ctx, head, name)
	if err != nil {
		return nil, err
	}
	heads := make(map[string]struct{})
	for _, key := range keys {
		item, _, _, ok := controlplane.SplitGateCheckKey(key)
		if !ok {
			continue
		}
		check, err := r.loadGateCheck(ctx, item, head, name)
		if err != nil {
			return nil, err
		}
		if check.AttemptID == "" || check.AttemptID == publisherID {
			continue
		}
		attempt, err := r.store.Attempt(ctx, check.AttemptID)
		if err != nil {
			return nil, err
		}
		run, ok := attempt.Gate()
		if attempt.GateResult != nil && ok && attempt.GateResult.Status == "pass" &&
			attempt.StartHead != head && sameGate(run.Definition, gate) {
			heads[attempt.StartHead] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(heads)), nil
}

func gateCheckState(head string, attempt controlplane.AttemptRecord, carried []string) (github.CheckState, error) {
	result := attempt.GateResult
	gate, _ := attempt.Gate()
	name := gate.Name
	state := github.CheckState{Status: "completed", Conclusion: "failure", Title: name + " " + result.Status}
	if result.Status == "pass" {
		state.Conclusion = "success"
	}
	if result.Status == "error" {
		state.Summary = result.Error
	} else {
		text, err := gateReportText(attempt)
		if err != nil {
			return github.CheckState{}, err
		}
		state.Summary = text
	}
	if head != attempt.StartHead {
		state.Title = "Pass carried from " + attempt.StartHead[:min(len(attempt.StartHead), 7)]
		state.Summary = fmt.Sprintf("Pass carried from %s.\n\n%s", attempt.StartHead, state.Summary)
	}
	if result.Status == "pass" {
		for _, runHead := range carried {
			if runHead != attempt.StartHead {
				state.Summary = strings.TrimSuffix(state.Summary, "\n") + "\n\nAlso carried from " + runHead + "."
			}
		}
	}
	return state, nil
}

func gateReportText(attempt controlplane.AttemptRecord) (string, error) {
	result := attempt.GateResult
	exit := 0
	if result.Status == "fail" {
		exit = 1
	}
	report, err := target.ParseCheckReport(result.Report, exit)
	if err != nil {
		gate, _ := attempt.Gate()
		return "", fmt.Errorf("read report for gate %q on %s: %w", gate.Name, attempt.StartHead, err)
	}
	return report.Render(""), nil
}
