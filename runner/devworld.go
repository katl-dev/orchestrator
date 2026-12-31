package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

// Entries protect both a reservation in flight and an up world. All fields
// apart from the immutable identity, folder, cancel and done are guarded by mu.
type developmentWorld struct {
	attempt, folder                     string
	vm                                  int
	cancel                              context.CancelCauseFunc
	done                                chan struct{}
	building, opening, closing, cleaned bool
}

func developmentID(attempt string) string { return attempt + "-dev" }

func (r *Runner) developmentBuilding(attempt string) bool {
	w := r.developVM[developmentID(attempt)]
	return w != nil && w.building
}

func parseWorldSetup(args []string) (target.UpSetup, error) {
	setup := target.UpSetup{Nodes: 1}
	seen := make(map[string]bool)
	usage := errors.New("usage: world open [--nodes N] [--setup TEXT]")
	for len(args) > 0 {
		if len(args) < 2 || seen[args[0]] {
			return setup, usage
		}
		seen[args[0]] = true
		switch args[0] {
		case "--nodes":
			n, err := strconv.ParseInt(args[1], 10, 32)
			if err != nil || n < 1 {
				return setup, usage
			}
			setup.Nodes = int(n)
		case "--setup":
			setup.Config = args[1]
		default:
			return setup, usage
		}
		args = args[2:]
	}
	return setup, nil
}

// reserveDevelopmentWorld checks capacity and pauses the clock atomically.
func (r *Runner) reserveDevelopmentWorld(ctx context.Context, attemptID string, setup target.UpSetup) (*attempt, *developmentWorld, *turnHold, context.Context, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.attempts[attemptID]
	if a == nil || a.clock == nil || a.stopRequested || ctx.Err() != nil {
		return nil, nil, nil, nil, errors.New("the turn is closed")
	}
	lease := a.lease
	if len(lease.GetJourneyBuild().GetArgs()) == 0 || len(lease.GetJourneyUp().GetArgs()) == 0 || len(lease.GetJourneyClean().GetArgs()) == 0 {
		return nil, nil, nil, nil, errors.New("journeys.build, up and clean must be configured")
	}
	if missing := r.missingRequestLabels(lease.GetJourneyRequires()); len(missing) > 0 {
		return nil, nil, nil, nil, fmt.Errorf("runner lacks %s", strings.Join(missing, ", "))
	}
	id := developmentID(attemptID)
	if r.developVM[id] != nil {
		return nil, nil, nil, nil, errors.New("the attempt already has a development world")
	}
	if a.activeRequest != nil {
		return nil, nil, nil, nil, fmt.Errorf("request %d is still in flight. Wait for it or cancel it before opening a world", a.activeRequest.number)
	}
	if !r.fitsUnclaimed(map[string]int32{"build": 1, "vm": int32(setup.Nodes)}) {
		return nil, nil, nil, nil, errors.New("no build or vm slots are free for a development world")
	}
	hold := a.clock.pause()
	if hold == nil {
		return nil, nil, nil, nil, errors.New("the turn has no request time left")
	}
	folder, _, err := r.newRequestFolder(lease)
	if err != nil {
		hold.release()
		return nil, nil, nil, nil, err
	}
	within, stop := context.WithTimeout(ctx, millis(lease.GetJourneyTimeoutMillis()))
	job, cancel := context.WithCancelCause(within)
	w := &developmentWorld{
		attempt: attemptID,
		vm:      setup.Nodes,
		folder:  folder,
		done:    make(chan struct{}),
		cancel: func(cause error) {
			cancel(cause)
			stop()
		},
		building: true,
		opening:  true,
	}
	r.held["build"]++
	r.developVM[id] = w
	return a, w, hold, job, nil
}

func (r *Runner) openDevelopmentWorld(ctx context.Context, call *apitransport.WorldCall) string {
	setup, err := parseWorldSetup(call.Arguments)
	if err != nil {
		refuseWorldCall(call, err.Error())
		return ""
	}
	a, w, hold, job, err := r.reserveDevelopmentWorld(ctx, call.Attempt, setup)
	if err != nil {
		refuseWorldCall(call, err.Error())
		return ""
	}
	id := developmentID(call.Attempt)
	call.World = id
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		w.opening = false
		close(w.done)
		r.forgetCleanedDevelopmentWorld(id, w)
	}()
	watchDone := watchRequestHold(job, hold, w.cancel)
	artifacts, err := r.buildWorktree(job, a.lease, w.folder, id, &requestEvent{})
	var stop *commandStopError
	if errors.As(err, &stop) {
		// Like serveOperation, keep the worktree and build reservation
		// until restart adoption can stop the unobserved command unit.
		w.cancel(err)
		<-watchDone
		r.reportRequestError(a, err)
		call.Error = err.Error()
		return ""
	}
	r.mu.Lock()
	w.building = false
	r.held["build"]--
	if r.runCtx != nil {
		r.reportRequestError(a, r.startWaiting(r.runCtx))
	}
	r.mu.Unlock()
	var up target.UpOutput
	if err == nil {
		up, err = r.startWorld(job, a.lease, target.UpInput{
			ID:        id,
			Purpose:   target.PurposeDevelop,
			Artifacts: artifacts,
			Setup:     setup,
			Source:    r.layout.worktree(a.lease.GetWorkItem()),
		})
	}
	if cause := context.Cause(job); cause != nil {
		call.TimedOut = errors.Is(cause, errRequestSpent) || errors.Is(cause, context.DeadlineExceeded)
		err = errors.Join(err, cause)
	}
	w.cancel(nil)
	<-watchDone
	hold.release()
	if err != nil {
		// The caller's timeout must not prevent cleanup. Persisted worlds
		// whose clean fails retain their slots for the disk reconcile.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), developmentCleanupTimeout(a.lease))
		defer cancel()
		releaseErr := r.releaseWorld(cleanup, id)
		if releaseErr == nil {
			r.mu.Lock()
			w.cleaned = true
			r.mu.Unlock()
		}
		visible := filepath.Join(sandboxlayout.RequestsDir, filepath.Base(w.folder))
		call.Error = strings.ReplaceAll(errors.Join(err, releaseErr).Error(), w.folder, visible)
		return strings.ReplaceAll(commandLogTail(filepath.Join(w.folder, "log")), w.folder, visible) + "\n" + visible + "\n"
	}
	var output strings.Builder
	for _, position := range up.Positions {
		_, _ = fmt.Fprintf(&output, "%s (%s): %s\n", position.Name, position.Kind, strings.Join(position.Tools, " "))
	}
	status := 0
	call.ExitStatus = &status
	return output.String()
}

// forgetCleanedDevelopmentWorld runs with mu held. A closing or opening
// call still owns the identifier until it has finished releasing it.
func (r *Runner) forgetCleanedDevelopmentWorld(id string, w *developmentWorld) {
	if w.cleaned && !w.opening && !w.closing && r.developVM[id] == w {
		delete(r.developVM, id)
	}
}

var errNoDevelopmentWorld = errors.New("the attempt has no development world")

func (r *Runner) closeDevelopmentWorld(ctx context.Context, attempt string) error {
	id := developmentID(attempt)
	r.mu.Lock()
	w := r.developVM[id]
	if w == nil {
		r.mu.Unlock()
		return errNoDevelopmentWorld
	}
	if w.closing {
		r.mu.Unlock()
		return errors.New("the development world is already closing")
	}
	w.closing = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		w.closing = false
		r.forgetCleanedDevelopmentWorld(id, w)
	}()
	if w.cancel != nil {
		w.cancel(errTurnEnded)
		select {
		case <-w.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.mu.Lock()
	building := w.building
	r.mu.Unlock()
	if building {
		return &commandStopError{errors.New("the development world build could not be stopped")}
	}
	if err := r.releaseWorld(ctx, id); err != nil {
		return err
	}
	r.mu.Lock()
	w.cleaned = true
	r.mu.Unlock()
	return nil
}

func (r *Runner) developmentCall(ctx context.Context, call *apitransport.WorldCall, spec unitSpec) {
	switch call.Tool {
	case "open":
		if output := r.openDevelopmentWorld(ctx, call); output != "" {
			if err := os.WriteFile(spec.Stdout, []byte(output), 0o600); err != nil {
				call.Error = err.Error()
			}
		}
	case "close":
		if len(call.Arguments) != 0 {
			refuseWorldCall(call, "usage: world close")
			return
		}
		call.World = developmentID(call.Attempt)
		err := r.closeDevelopmentWorld(ctx, call.Attempt)
		if errors.Is(err, errNoDevelopmentWorld) {
			refuseWorldCall(call, err.Error())
		} else if err != nil {
			call.Error = err.Error()
		} else {
			status := 0
			call.ExitStatus = &status
		}
	}
}

// developmentCleanupTimeout bounds how long a failed open may spend releasing
// its world. The journey timeout covers the clean command and the host-manager
// timeouts cover the surrounding unit calls. developmentDeadline promises the
// caller this same time so the cleanup and reply bounds stay in sync.
func developmentCleanupTimeout(lease *apiv1.Lease) time.Duration {
	return millis(lease.GetJourneyTimeoutMillis()) + 3*hostManagerTimeout
}

func (r *Runner) developmentDeadline(attempt string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a := r.attempts[attempt]; a != nil {
		return millis(a.lease.GetJourneyTimeoutMillis()) + developmentCleanupTimeout(a.lease)
	}
	return 0
}
