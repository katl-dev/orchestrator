package workitem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/target"
)

func sameGate(a, b target.Gate) bool {
	// Compare the persisted representation of the definition.
	aJSON, _ := json.Marshal(a)
	bJSON, _ := json.Marshal(b)
	return bytes.Equal(aJSON, bJSON)
}

func gateResultOnHead(results []controlplane.RecordedGateResult, check gateCheck, pr PRFact, name string, gate target.Gate) (controlplane.RecordedGateResult, bool) {
	var carried controlplane.RecordedGateResult
	var sawDirect bool
	for _, result := range slices.Backward(results) {
		if result.Name != name {
			continue
		}
		if result.Head == pr.Head {
			if !sawDirect && sameGate(result.Definition, gate) {
				return result, true
			}
			sawDirect = true
			continue
		}
		if check.PR == pr.Number && result.AttemptID == check.AttemptID && result.Status == "pass" {
			carried = result
		}
	}
	return carried, carried.AttemptID != "" && sameGate(carried.Definition, gate)
}

func (r reconciler) carryGate(ctx context.Context, item controlplane.Key, pr PRFact, name string, gate target.Gate, observation *checkObservation) (controlplane.RecordedGateResult, error) {
	for _, result := range slices.Backward(observation.gateResults) {
		if result.Name == name {
			ok, err := r.canCarryGate(ctx, item, pr, gate, result)
			if ok || err != nil {
				return result, err
			}
			break
		}
	}
	return controlplane.RecordedGateResult{}, nil
}

func (r reconciler) canCarryGate(ctx context.Context, item controlplane.Key, pr PRFact, gate target.Gate, result controlplane.RecordedGateResult) (bool, error) {
	if result.Head == pr.Head || result.Status != "pass" || !sameGate(result.Definition, gate) {
		return false, nil
	}
	check, err := r.loadGateCheck(ctx, item, result.Head, result.Name)
	if err != nil || check.PR != pr.Number || check.AttemptID != result.AttemptID {
		return false, err
	}
	currentEnv, known, err := r.store.CommitEnvironment(ctx, pr.Head)
	if err != nil || !known {
		return false, err
	}
	runEnv, known, err := r.store.CommitEnvironment(ctx, result.Head)
	if err != nil || !known || runEnv != currentEnv {
		return false, err
	}
	diff, err := r.repo.TreeDiff(ctx, result.Head, pr.Head)
	return err == nil && !diffMatches(gate.Paths, diff), carryPathError(err)
}

func carryPathError(err error) error {
	var status *github.StatusError
	if errors.As(err, &status) && status.Status >= http.StatusBadRequest && status.Status < http.StatusInternalServerError {
		// The earlier commit may no longer be available.
		return nil
	}
	return err
}

// runnerGates reports when it has finished dispatching and publishing the
// runner gates, so a different step may use the WorkItem's lease demand.
func (r reconciler) runnerGates(ctx context.Context, item controlplane.Key, issue int, pr PRFact, attempts []controlplane.AttemptRecord, gates map[string]target.Gate, configCommit string, observation *checkObservation) (time.Duration, bool, error) {
	// A pull request the App did not open has no gate checks to publish, so
	// nothing is left to dispatch and the lease demand may be used.
	app, err := r.repo.AppAccountID(ctx)
	if err != nil || pr.AuthorID != app {
		return interval, true, err
	}
	if pr.BaseOID == "" {
		return 0, false, fmt.Errorf("pull request #%d lacks a base commit for runner gates", pr.Number)
	}
	type wantedCheck struct {
		row    gateCheck
		result controlplane.RecordedGateResult
		pr     int
	}
	var checks []wantedCheck
	var next string
	var nextCheck gateCheck
	for _, name := range observation.runnerGates {
		gate := gates[name]
		check, err := r.loadGateCheck(ctx, item, pr.Head, name)
		if err != nil {
			return 0, false, err
		}
		if result, ok := gateResultOnHead(observation.gateResults, check, pr, name, gate); ok {
			checkPR := check.PR
			if checkPR == 0 {
				checkPR = pr.Number
			}
			checks = append(checks, wantedCheck{check, result, checkPR})
			continue
		}
		if gate.Paths != nil && !observation.changed.Truncated {
			result, err := r.carryGate(ctx, item, pr, name, gate, observation)
			if err != nil {
				return 0, false, err
			}
			if result.AttemptID != "" {
				checks = append(checks, wantedCheck{check, result, pr.Number})
				continue
			}
		}
		if next == "" {
			next, nextCheck = name, check
		}
	}

	// Resolve all path reads before writing checks or posting demand.
	wait := interval
	var publishing bool
	for _, check := range checks {
		progress, err := r.keepGateCheck(ctx, check.row, check.pr, pr.Head, check.result.Name, check.result.AttemptID, check.pr == pr.Number)
		if err != nil {
			return 0, false, err
		}
		if progress.After > 0 {
			wait = min(wait, progress.After)
		}
		publishing = publishing || !progress.Done
	}
	if publishing || next == "" {
		return wait, !publishing, nil
	}
	if delay := gateRetryDelay(r.now(), attempts, pr.Head, next); delay > 0 {
		return min(wait, delay), false, nil
	}
	if nextCheck.PR != pr.Number {
		// Capture the PR before leasing so settlement can still identify it
		// when the PR moves or is replaced during a run.
		nextCheck.PR, nextCheck.AttemptID = pr.Number, ""
		if err := nextCheck.save(ctx, r.store, ""); err != nil {
			return 0, false, err
		}
	}
	// Want replaces demand by WorkItem, and Sync consumes the generation once.
	return wait, false, r.leases.Want(controlplane.Job{
		Generation: nextGeneration(attempts),
		Grant:      controlplane.Grant{WorkItem: item.ID, Charged: []int{issue}, StartHead: pr.Head, Inputs: controlplane.LeaseInputs{KindInputs: controlplane.GateWant{Name: next, ConfigCommit: configCommit, Base: pr.BaseOID}}},
	})
}

func (r reconciler) keepFinishedGate(ctx context.Context, item controlplane.Key, pr *PRFact, attempt controlplane.AttemptRecord) (github.Progress, error) {
	gate, _ := attempt.Gate()
	check, err := r.loadGateCheck(ctx, item, attempt.StartHead, gate.Name)
	if err != nil {
		return github.Progress{}, err
	}
	current := pr != nil && !pr.Closed && !pr.Merged && pr.Head == attempt.StartHead
	prNumber := check.PR
	if prNumber == 0 && current {
		prNumber = pr.Number
	}
	if pr != nil && pr.Number == prNumber {
		app, err := r.repo.AppAccountID(ctx)
		if err != nil {
			return github.Progress{}, err
		}
		if pr.AuthorID != app {
			// A previously granted result on a foreign PR has no check to
			// publish. Settle the lease while retaining its result in the store.
			return github.Progress{Done: true}, nil
		}
	}
	return r.keepGateCheck(ctx, check, prNumber, attempt.StartHead, gate.Name, attempt.ID,
		current && pr.Number == prNumber)
}

func gateRetryDelay(now time.Time, attempts []controlplane.AttemptRecord, head, name string) time.Duration {
	var last controlplane.AttemptRecord
	var backoff time.Duration
	for _, attempt := range slices.Backward(attempts) {
		gate, ok := attempt.Gate()
		if !ok || gate.Name != name || attempt.StartHead != head {
			continue
		}
		if attempt.GateResult != nil || attempt.Ended.IsZero() {
			break
		}
		if last.ID == "" {
			last = attempt
			backoff = time.Minute
		} else {
			backoff = min(2*backoff, 30*time.Minute)
		}
	}
	if last.ID == "" {
		return 0
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(last.ID))
	jitter := time.Duration(hash.Sum64() % uint64(backoff/5))
	return max(0, last.Ended.Add(backoff-jitter).Sub(now))
}
