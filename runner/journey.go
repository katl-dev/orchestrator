package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

func (r *Runner) prepareJourneyWorld(ctx context.Context, lease *apiv1.Lease, env sandbox.Env) error {
	id := lease.GetAttemptId()
	if _, err := r.callerWorld(ctx, id); err == nil {
		// A ready world survives an interrupted preparation.
		return nil
	} else if !errors.Is(err, errNoCallerWorld) {
		return err
	}
	setup := lease.GetJourneySetup()
	if setup == nil {
		return errors.New("journeys.up: the lease carries no journey setup")
	}
	if len(lease.GetJourneyBuild().GetArgs()) == 0 {
		return errors.New("journeys.build: the lease carries no build command")
	}
	artifacts, err := r.buildJourney(ctx, lease, env)
	if err != nil {
		return fmt.Errorf("journeys.build: %w", err)
	}
	_, err = r.startWorld(ctx, lease, target.UpInput{
		ID: id, Purpose: target.PurposeJourney, Artifacts: artifacts,
		Setup: target.UpSetup{Nodes: int(setup.GetNodes()), Config: setup.GetConfig()},
	})
	if err != nil {
		return fmt.Errorf("journeys.up: %w", err)
	}
	return nil
}

func (r *Runner) buildJourney(ctx context.Context, lease *apiv1.Lease, env sandbox.Env) (_ []string, err error) {
	// The build and dependency setup mount the work item's cache, although
	// the journey agent itself has no cache.
	seed, cancel := context.WithTimeout(ctx, millis(lease.GetCommandTimeoutMillis()))
	err = r.layout.seedCache(seed, lease.GetWorkItem(), env.ID)
	cancel()
	if err != nil {
		return nil, err
	}
	checkout, cleanup, err := r.checkWorktree(ctx, lease, lease.GetStartHead())
	if err != nil {
		return nil, err
	}
	defer func() {
		var stop *commandStopError
		if !errors.As(err, &stop) {
			cleanup()
		}
	}()
	if _, err := r.fetchCheckDependencies(ctx, lease, buildOperation, env, checkout, lease.GetStartHead()); err != nil {
		return nil, err
	}
	artifacts := filepath.Join(r.layout.reportsDir(lease.GetWorkItem(), lease.GetAttemptId()), "build", "artifacts")
	// An interrupted build is repeated with an empty artifacts folder.
	if err := r.layout.remove(artifacts); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(artifacts, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.Lstat(artifacts)
	if err != nil {
		return nil, err
	}
	input, err := json.Marshal(target.BuildInput{ID: lease.GetAttemptId(), Output: artifacts})
	if err != nil {
		return nil, err
	}
	state, spec, err := r.runOperation(ctx, lease, journeyBuild(lease), checkout, env, input, commandOptions{output: artifacts})
	if err != nil {
		return nil, err
	}
	paths, err := readBuildOutput(state, spec.Stdout, artifacts, dir)
	if err != nil {
		return nil, err
	}
	absolute := make([]string, len(paths))
	for i, path := range paths {
		absolute[i] = filepath.Join(artifacts, path)
	}
	return absolute, nil
}

// A valid result alone determines whether the world is kept for the judge.
// The world ID makes both dispositions safe to repeat.
func (r *Runner) disposeJourneyWorld(ctx context.Context, a *attempt, body []byte) {
	template, err := roles.Load(a.lease.GetRole())
	if err != nil {
		return
	}
	resultContext, err := r.attemptResultContext(a)
	if err != nil || template.Validate(body, resultContext) != nil {
		return
	}
	var journey struct {
		Outcomes  []struct{ Status string }
		Surprises []json.RawMessage
	}
	if err := json.Unmarshal(body, &journey); err != nil {
		return
	}
	failed := len(journey.Surprises) != 0
	for _, outcome := range journey.Outcomes {
		failed = failed || outcome.Status == "fail" || outcome.Status == "unreached"
	}
	id := a.lease.GetAttemptId()
	if failed {
		err = r.keepWorld(ctx, id)
	} else {
		err = r.releaseWorld(ctx, id)
	}
	if err != nil {
		slog.Warn("dispose journey world", "attempt", id, "error", err)
	}
}
