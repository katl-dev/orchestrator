package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

const buildOperation = "journeys.build"

var (
	requestSlots    = map[string]int32{"build": 1}
	errAgentCancel  = errors.New("cancelled by the agent")
	errRequestSpent = errors.New("request runtime spent")
	errTurnEnded    = errors.New("turn ended")
)

type requestRun struct {
	number int
	build  bool
	folder string
	cancel context.CancelCauseFunc
	done   chan struct{}
	// Published by closing done.
	report string
	status int
	err    error
}

type requestEvent struct {
	Action        string   `json:"action"`
	Number        int      `json:"number,omitempty"`
	Operation     string   `json:"operation,omitempty"`
	Selectors     []string `json:"selectors"`
	Outcome       string   `json:"outcome,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	Tree          string   `json:"tree,omitempty"`
	Environment   string   `json:"environment,omitempty"`
	ExitStatus    *int     `json:"exit_status,omitempty"`
	MachineDigest string   `json:"machine_digest,omitempty"`
}

func decodeRequestArguments(reader io.Reader) ([]string, bool) {
	var payload json.RawMessage
	if err := json.NewDecoder(io.LimitReader(reader, maxEventData)).Decode(&payload); err != nil {
		return nil, false
	}
	if payload[0] == '[' {
		// A turn adopted after an upgrade may still run the old bound client.
		var args []string
		if err := json.Unmarshal(payload, &args); err != nil {
			return nil, false
		}
		return args, true
	}
	var request requestArguments
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, false
	}
	args := make([]string, len(request.Args))
	for i, arg := range request.Args {
		args[i] = string(arg)
	}
	return args, false
}

func (r *Runner) serveRequest(ctx context.Context, caller Caller, conn net.Conn) {
	received := time.Now()
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetReadDeadline(received.Add(serviceHeaderTimeout)); err != nil {
		return
	}
	args, legacy := decodeRequestArguments(conn)

	r.mu.Lock()
	a := r.attempts[caller.Attempt]
	wait := (agent.Capabilities{}).RequestWait()
	if a != nil {
		if _, harness, _, err := r.attemptHarness(a.lease); err == nil {
			wait = harness.Capabilities().RequestWait()
		}
	}
	reply, run, started := r.handleRequest(ctx, a, args, legacy)
	r.mu.Unlock()
	// The timer and client bound the wait. Bound each stalled write separately
	// so slow admission cannot use up the time to send a started request's number.
	enc := json.NewEncoder(conn)
	send := func(reply requestReply) error {
		if err := conn.SetWriteDeadline(time.Now().Add(serviceHeaderTimeout)); err != nil {
			return err
		}
		return enc.Encode(reply)
	}
	if run == nil {
		_ = send(reply)
		return
	}
	if started {
		if err := send(requestReply{Text: fmt.Sprintf("%d\n", run.number)}); err != nil {
			return
		}
	}
	timer := time.NewTimer(time.Until(received.Add(wait - wait/10)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-run.done:
		reply = requestReply{Text: run.report, Status: run.status, Final: true}
	case <-timer.C:
		reply = requestReply{Text: fmt.Sprintf("request %d is still running\n", run.number), Final: true}
	}
	_ = send(reply)
}

// handleRequest checks and reserves everything in the same critical section.
func (r *Runner) handleRequest(ctx context.Context, a *attempt, args []string, legacy bool) (requestReply, *requestRun, bool) {
	event := requestEvent{Action: "refused", MachineDigest: r.machineDigest}
	answer := func(status int, text string) (requestReply, *requestRun, bool) {
		return requestReply{Text: text, Status: status, Final: true}, nil, false
	}
	refuse := func(reason string) (requestReply, *requestRun, bool) {
		event.Reason = strings.Join(strings.Fields(reason), " ")
		if a != nil && a.clock != nil {
			r.reportRequestError(a, r.runnerEvent(r.db, a, apitransport.EventRequest, event))
		}
		return answer(2, event.Reason+"\n")
	}

	if a == nil || a.clock == nil || a.stopRequested || ctx.Err() != nil {
		return refuse("the turn is closed")
	}
	for i, arg := range args {
		if !utf8.ValidString(arg) {
			return refuse(fmt.Sprintf("argument %d is not valid UTF-8: %q", i+1, arg))
		}
		if legacy && strings.ContainsRune(arg, utf8.RuneError) {
			return refuse(fmt.Sprintf("argument %d may contain invalid UTF-8. The older request client cannot distinguish replacement characters from invalid bytes", i+1))
		}
	}
	if len(args) == 1 && args[0] == "list" {
		return answer(0, r.listRequests(a.lease))
	}
	if len(args) == 2 && (args[0] == "wait" || args[0] == "cancel") {
		number, err := strconv.Atoi(args[1])
		if err != nil || number < 1 {
			return refuse("a positive request number is required")
		}
		event.Number = number
		run := a.requests[number]
		if run == nil {
			folder := filepath.Join(r.layout.requestsDir(a.lease), strconv.Itoa(number))
			if info, err := os.Stat(folder); err == nil && info.IsDir() {
				return refuse("the runner restarted before this request could be recovered. Ask again")
			}
			return refuse("unknown request number")
		}
		if args[0] == "cancel" {
			run.cancel(errAgentCancel)
			return answer(0, fmt.Sprintf("cancellation requested for %d\n", number))
		}
		return requestReply{}, run, false
	}

	var op operation
	var selectors []string
	switch {
	case len(args) == 1 && args[0] == "build":
		op = journeyBuild(a.lease)
		event.Operation = op.name
		if len(op.command.GetArgs()) == 0 {
			return refuse("journeys.build is not configured")
		}
	case len(args) >= 2 && args[0] == "gate":
		event.Operation, selectors = args[1], args[2:]
		event.Selectors = selectors
		var rule *apiv1.GateRequest
		for _, gate := range a.lease.GetGates() {
			if gate.GetName() == args[1] && len(gate.GetCommand().GetArgs()) > 0 {
				op, rule = leasedGateOperation(gate.GetName(), gate), gate.GetRequest()
				break
			}
		}
		if rule == nil {
			return refuse(fmt.Sprintf("gate %q is not requestable", args[1]))
		}
		if len(selectors) > 0 {
			pattern, err := regexp.Compile(rule.GetSelect())
			if rule.GetSelect() == "" || err != nil {
				return refuse("the gate takes no selectors")
			}
			if int64(len(selectors)) > rule.GetMax() {
				return refuse(fmt.Sprintf("the gate takes at most %d selectors", rule.GetMax()))
			}
			for _, selector := range selectors {
				if !pattern.MatchString(selector) {
					return refuse(fmt.Sprintf("selector %q does not match %q", selector, rule.GetSelect()))
				}
			}
		}
	default:
		return refuse("usage: request list | build | gate <name> [selector...] | wait <n> | cancel <n>")
	}
	if missing := r.missingRequestLabels(op.requires); len(missing) > 0 {
		return refuse("runner lacks " + strings.Join(missing, ", "))
	}
	if op.timeout <= 0 {
		return refuse(op.name + " has no command timeout")
	}
	if a.activeRequest != nil || r.developmentBuilding(a.lease.GetAttemptId()) {
		return refuse("a request is already in flight")
	}
	if r.machineDigest == "" {
		return refuse("the runner has not recorded its machine yet")
	}
	if !r.fitsUnclaimed(requestSlots) {
		return refuse("no build slot is free for a request")
	}
	hold := a.clock.pause()
	if hold == nil {
		return refuse("the turn has no request time left")
	}
	folder, number, err := r.newRequestFolder(a.lease)
	if err != nil {
		hold.release()
		return refuse(err.Error())
	}
	event.Number, event.Action = number, "started"
	if err := r.runnerEvent(r.db, a, apitransport.EventRequest, event); err != nil {
		hold.release()
		r.reportRequestError(a, err)
		return answer(1, "could not record the request\n")
	}
	job, cancel := context.WithCancelCause(ctx)
	run := &requestRun{number: number, build: args[0] == "build", folder: folder, cancel: cancel, done: make(chan struct{})}
	if a.requests == nil {
		a.requests = make(map[int]*requestRun)
	}
	a.requests[number], a.activeRequest = run, run
	r.held["build"]++
	r.running.Go(func() { r.serveOperation(job, a, run, hold, op, event) })
	return requestReply{}, run, true
}

func journeyBuild(lease *apiv1.Lease) operation {
	return operation{
		name:     buildOperation,
		command:  lease.GetJourneyBuild(),
		timeout:  time.Duration(lease.GetJourneyTimeoutMillis()) * time.Millisecond,
		requires: lease.GetJourneyRequires(),
	}
}

func (r *Runner) missingRequestLabels(requires []string) []string {
	labels := r.labels()
	var missing []string
	for _, label := range requires {
		if !slices.Contains(labels, label) {
			missing = append(missing, label)
		}
	}
	return missing
}

func (r *Runner) listRequests(lease *apiv1.Lease) string {
	var list strings.Builder
	write := func(name string, op operation, rule string) {
		availability := "available"
		if op.timeout <= 0 {
			availability = "no timeout configured"
		} else if missing := r.missingRequestLabels(op.requires); len(missing) > 0 {
			availability = "runner lacks " + strings.Join(missing, ", ")
		}
		_, _ = fmt.Fprintf(&list, "%s (%s, %s) %s\n", name, op.timeout, availability, rule)
	}
	if op := journeyBuild(lease); len(op.command.GetArgs()) > 0 {
		write("build", op, "no selectors")
	}
	for _, gate := range lease.GetGates() {
		if rule := gate.GetRequest(); rule != nil && len(gate.GetCommand().GetArgs()) > 0 {
			selection := "no selectors"
			if rule.GetSelect() != "" {
				selection = fmt.Sprintf("at most %d selectors matching %q", rule.GetMax(), rule.GetSelect())
			}
			write("gate "+gate.GetName(), leasedGateOperation(gate.GetName(), gate), selection)
		}
	}
	if list.Len() == 0 {
		return "no operations are requestable\n"
	}
	return list.String()
}

// fitsUnclaimed leaves capacity for each live waiting step. A preparing
// attempt's build and any VM slots are already accounted for by heldSlot.
func (r *Runner) fitsUnclaimed(slots map[string]int32) bool {
	for name, count := range slots {
		if count <= 0 {
			continue
		}
		free := r.cfg.Slots[name] - r.heldSlot(name)
		for _, waiting := range r.waiting {
			if waiting.phase == ended || waiting.stopRequested || waiting.cancelPrepare != nil {
				continue
			}
			if waiting.prepared == nil && name == "build" {
				free--
			} else {
				free -= int(r.additionalSlots(waiting, waiting.waitingSlots())[name])
			}
		}
		if free < int(count) {
			return false
		}
	}
	return true
}

func (d *diskLayout) requestsDir(lease *apiv1.Lease) string {
	return filepath.Join(d.reportsDir(lease.GetWorkItem(), lease.GetAttemptId()), "requests")
}

func (r *Runner) newRequestFolder(lease *apiv1.Lease) (string, int, error) {
	parent := r.layout.requestsDir(lease)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return "", 0, err
	}
	number := 1
	for _, entry := range entries {
		if n, err := strconv.Atoi(entry.Name()); entry.IsDir() && err == nil {
			number = max(number, n+1)
		}
	}
	folder := filepath.Join(parent, strconv.Itoa(number))
	// Existing folders are used only to advance the number, even on adoption.
	return folder, number, os.Mkdir(folder, 0o700)
}

func watchRequestHold(ctx context.Context, hold *turnHold, cancel context.CancelCauseFunc) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
		case <-hold.spent:
			cancel(errRequestSpent)
		}
	}()
	return done
}

func (r *Runner) serveOperation(ctx context.Context, a *attempt, run *requestRun, hold *turnHold, op operation, event requestEvent) {
	watchDone := watchRequestHold(ctx, hold, run.cancel)
	lease := a.lease
	rendered, err := r.executeRequest(ctx, lease, run, op, &event)
	cause := context.Cause(ctx)
	run.cancel(nil)
	<-watchDone
	event.Action = "ended"
	var stop *commandStopError
	switch {
	case errors.As(err, &stop):
		run.err = err
		event.Outcome, event.Reason = "error", err.Error()
	case cause != nil:
		event.Outcome, event.Reason = "stopped", cause.Error()
	case err != nil:
		event.Outcome, event.Reason = "error", err.Error()
	}
	if event.Outcome != "pass" {
		run.status = 1
	}
	visible := filepath.Join(sandboxlayout.RequestsDir, strconv.Itoa(run.number))
	if event.Reason != "" {
		rendered = target.RenderError(op.name, strings.TrimSpace(commandLogTail(filepath.Join(run.folder, "log"))+"\n"+event.Reason))
	}
	run.report = strings.TrimRight(strings.ReplaceAll(rendered, run.folder, visible), "\n") + "\n"
	if event.Tree != "" {
		run.report += "Tree " + event.Tree + "\n"
	}
	run.report += visible + "\n"

	r.mu.Lock()
	defer r.mu.Unlock()
	defer close(run.done)
	r.reportRequestError(a, r.runnerEvent(r.db, a, apitransport.EventRequest, event))
	if run.err != nil {
		r.reportRequestError(a, run.err)
		return
	}
	hold.release()
	a.activeRequest = nil
	r.held["build"]--
	// Work woken by a released slot belongs to the runner, independent of the
	// requesting attempt's listener.
	if r.runCtx != nil {
		r.reportRequestError(a, r.startWaiting(r.runCtx))
	}
}

func (r *Runner) reportRequestError(a *attempt, err error) {
	if err != nil {
		select {
		case r.failures <- fmt.Errorf("attempt %s request: %w", a.lease.GetAttemptId(), err):
		default:
		}
	}
}

func (r *Runner) closeRequests(a *attempt) error {
	r.mu.Lock()
	a.clock = nil
	run := a.activeRequest
	if run != nil {
		run.cancel(errTurnEnded)
	}
	r.mu.Unlock()
	if run != nil {
		<-run.done
		return run.err
	}
	return nil
}

// Artifact cleanup is repeatable and keeps each request's report and evidence.
func (r *Runner) cleanArtifacts(lease *apiv1.Lease, keep string) error {
	parent := r.layout.requestsDir(lease)
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		folder := filepath.Join(parent, entry.Name())
		r.mu.Lock()
		dev := r.developVM[developmentID(lease.GetAttemptId())]
		protected := dev != nil && dev.folder == folder
		r.mu.Unlock()
		if entry.IsDir() && folder != keep && !protected {
			r.layout.cleanup(filepath.Join(folder, "artifacts"))
		}
	}
	return nil
}

func (r *Runner) cleanEndedArtifacts(a *attempt) {
	lease := a.lease
	if a.rebaseTurn != nil || a.rebaseConflict != nil || a.rebased != "" {
		dir := r.layout.rebaseWorktree(lease)
		r.running.Go(func() { r.layout.cleanup(dir) })
	}
	if len(lease.GetJourneyBuild().GetArgs()) > 0 {
		r.running.Go(func() { r.reportRequestError(a, r.cleanArtifacts(lease, "")) })
	}
}

func (r *Runner) executeRequest(ctx context.Context, lease *apiv1.Lease, run *requestRun, op operation, event *requestEvent) (string, error) {
	visible := filepath.Join(sandboxlayout.RequestsDir, strconv.Itoa(run.number))
	if run.build {
		id := fmt.Sprintf("%s-r%d", lease.GetAttemptId(), run.number)
		if _, err := r.buildWorktree(ctx, lease, run.folder, id, event); err != nil {
			return "", err
		}
		event.Outcome = "pass"
		return fmt.Sprintf("Build passed. Artifacts: %s\n", filepath.Join(visible, "artifacts")), nil
	}
	env, git, err := r.requestEnvironment(ctx, lease, run.folder, event)
	if err != nil {
		return "", err
	}
	evidence := filepath.Join(run.folder, "evidence")
	if err := os.Mkdir(evidence, 0o700); err != nil {
		return "", err
	}
	inspect, cancel := context.WithTimeout(ctx, millis(lease.GetCommandTimeoutMillis()))
	defer cancel()
	changed, err := r.requestChanged(inspect, git, event.Tree)
	if err != nil {
		return "", err
	}
	input, _ := json.Marshal(target.GateInput{Changed: changed, Select: event.Selectors, Evidence: evidence})
	state, _, err := r.runOperation(ctx, lease, op, r.layout.worktree(lease.GetWorkItem()), env, input, commandOptions{
		output:     evidence,
		requestDir: run.folder,
	})
	if err != nil {
		return "", err
	}
	event.ExitStatus = &state.ExitStatus
	_, stdout, _ := requestFiles(run.folder)
	if state.TimedOut {
		return "", fmt.Errorf("%s timed out", op.name)
	}
	if state.Failed && state.ExitStatus == 0 {
		return "", fmt.Errorf("%s did not exit normally", op.name)
	}
	report, err := r.readCheckReport(ctx, lease, state, stdout, event.Tree, target.MaxCommandDocumentBytes)
	if err != nil {
		return "", err
	}
	event.Outcome = "fail"
	if report.Passed {
		event.Outcome = "pass"
	}
	return report.Render(filepath.Join(visible, "log")), nil
}

// buildWorktree runs the same non-evidence build for requests and development worlds.
func (r *Runner) buildWorktree(ctx context.Context, lease *apiv1.Lease, folder, id string, event *requestEvent) ([]string, error) {
	if err := r.cleanArtifacts(lease, folder); err != nil {
		return nil, err
	}
	env, _, err := r.requestEnvironment(ctx, lease, folder, event)
	if err != nil {
		return nil, err
	}
	artifacts := filepath.Join(folder, "artifacts")
	if err := os.Mkdir(artifacts, 0o700); err != nil {
		return nil, err
	}
	artifactDir, err := os.Lstat(artifacts)
	if err != nil {
		return nil, err
	}
	input, _ := json.Marshal(target.BuildInput{ID: id, Output: artifacts})
	state, _, err := r.runOperation(ctx, lease, journeyBuild(lease), r.layout.worktree(lease.GetWorkItem()), env, input, commandOptions{
		output:     artifacts,
		requestDir: folder,
	})
	if err != nil {
		return nil, err
	}
	event.ExitStatus = &state.ExitStatus
	_, stdout, _ := requestFiles(folder)
	return readBuildOutput(state, stdout, artifacts, artifactDir)
}

func (r *Runner) requestEnvironment(ctx context.Context, lease *apiv1.Lease, folder string, event *requestEvent) (sandbox.Env, []string, error) {
	worktree := r.layout.worktree(lease.GetWorkItem())
	_, stdout, logPath := requestFiles(folder)
	for _, path := range []string{stdout, logPath} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return sandbox.Env{}, nil, err
		}
	}
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	inspect, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	git, err := r.worktreeGitArgs(inspect, worktree)
	if err != nil {
		return sandbox.Env{}, nil, err
	}
	tree, err := r.worktreeTree(inspect, git)
	if err != nil {
		return sandbox.Env{}, nil, err
	}
	event.Tree = tree
	if err := os.WriteFile(filepath.Join(folder, "tree"), []byte(tree+"\n"), 0o600); err != nil {
		return sandbox.Env{}, nil, err
	}

	env, err := r.realise(ctx, lease.GetWorkItem(), tree, lease.GetEnvironment().GetShell(), timeout)
	if err != nil {
		return sandbox.Env{}, nil, err
	}
	event.Environment = env.ID
	identity, err := os.ReadFile(r.layout.cacheIdentity(lease.GetWorkItem()))
	if err != nil {
		return sandbox.Env{}, nil, fmt.Errorf("read the worktree cache identity: %w", err)
	}
	if env.ID != string(identity) {
		return sandbox.Env{}, nil, errors.New("the worktree declares another environment. End the turn to reload it")
	}
	return env, git, nil
}

// readBuildOutput validates a build's exit and artifacts before they are used.
func readBuildOutput(state unitState, stdout, artifacts string, artifactDir os.FileInfo) ([]string, error) {
	if state.TimedOut {
		return nil, fmt.Errorf("%s timed out", buildOperation)
	}
	if state.Failed && state.ExitStatus == 0 {
		return nil, fmt.Errorf("%s did not exit normally", buildOperation)
	}
	if state.ExitStatus != 0 {
		return nil, fmt.Errorf("%s exited with status %d", buildOperation, state.ExitStatus)
	}
	data, err := readRegularFileLimit(stdout, target.MaxCommandDocumentBytes)
	if err != nil {
		return nil, fmt.Errorf("%s output: %w", buildOperation, err)
	}
	// A host operation can rename the directory that the Check profile
	// holds in place with a bind mount.
	dir, err := os.Lstat(artifacts)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(dir, artifactDir) {
		return nil, errors.New("journeys.build replaced its artifacts directory")
	}
	paths, err := target.ParseBuildOutput(data, artifacts)
	if err != nil {
		return nil, err
	}
	for i, path := range paths {
		paths[i] = filepath.Join(artifacts, path)
	}
	return paths, nil
}

func (r *Runner) requestChanged(ctx context.Context, git []string, tree string) ([]string, error) {
	main, err := runGit(ctx, "--git-dir", r.layout.mirror(), "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	base, err := runGit(ctx, append(slices.Clone(git), "merge-base", "HEAD", main)...)
	if err != nil {
		return nil, err
	}
	return gatePaths(ctx, git, base, tree)
}
