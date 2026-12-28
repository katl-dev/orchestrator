package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
	"google.golang.org/protobuf/proto"
)

type deliveryStep uint8

const (
	nextTurn deliveryStep = iota
	runningTurn
	nextCheck
	nextReload
	salvaging
)

func (s deliveryStep) usesBuild() bool { return s == nextCheck || s == nextReload }

type deliveryJob struct {
	round            int64
	step             deliveryStep
	lastFailure      roundFailure
	reports          []string
	session          *agent.Session
	result           *apiv1.AttemptResult
	commit           field.CommitMessage
	usageFinal       bool
	repaired         bool
	reloads          int
	lastReloadReport string
	reload           environmentRequest
	cancelCommand    context.CancelFunc
}

type deliveryTurn struct {
	eventsBase int64
	resume     *agent.Session
	usageBase  *apiv1.UsageSnapshot
}

func (t *deliveryTurn) streamPath(path string) string {
	if t.eventsBase == 0 {
		return path
	}
	// A crash before the new unit opens its stream must not replay the
	// preceding turn's bytes as events of the new turn.
	return path + "-" + strconv.FormatInt(t.eventsBase, 10)
}

func (t *deliveryTurn) totalUsage(current *agent.UsageReport) *agent.UsageReport {
	base := t.usageBase
	if base == nil {
		return current
	}
	tokens, _ := apitransport.DecodeTokens(base.GetUsage())
	total := &agent.UsageReport{
		Tokens: tokens, Loads: make(map[agent.LoadKind]map[string]agent.Tokens),
		Compactions:         int(base.GetCompactions()) + current.Compactions,
		CompactionsObserved: base.GetCompactionsObserved() && current.CompactionsObserved,
		LoadsObserved:       base.GetLoadsObserved() && current.LoadsObserved,
	}
	for model, usage := range current.Tokens {
		total.Tokens[model] = total.Tokens[model].Add(usage)
	}
	for kind, byModel := range base.GetLoads() {
		total.Loads[agent.LoadKind(kind)], _ = apitransport.DecodeTokens(byModel.GetTokens())
	}
	for kind, byModel := range current.Loads {
		if total.Loads[kind] == nil {
			total.Loads[kind] = make(map[string]agent.Tokens)
		}
		for model, usage := range byModel {
			total.Loads[kind][model] = total.Loads[kind][model].Add(usage)
		}
	}
	return total
}

func deliveryResult(previous *apiv1.AttemptResult, outcome measures.Outcome, need string) *apiv1.AttemptResult {
	result := proto.CloneOf(previous)
	result.Outcome, result.Need = string(outcome), need
	return result
}

// deliveryTurnEnded runs with mu held. Only the process that prepared the
// attempt can schedule more work. Adoption accounts for the last turn and
// stops, leaving the worktree for the next attempt.
func (r *Runner) deliveryTurnEnded(ctx context.Context, a *attempt, result *apiv1.AttemptResult, session *agent.Session, usage *agent.UsageReport, cause apitransport.TerminalCause) error {
	job := a.delivery
	if job == nil {
		a.adoptedDelivery = true
		if a.turn.usageBase == nil && len(usage.Tokens) == 0 && a.usageLatest != nil {
			result.Usage = a.usageLatest.GetUsage()
		}
		result.UsageFinal = false
	} else {
		job.session = session
		// Capture the continuation on the turn result itself. The checked push
		// persists that result atomically with its push intent.
		if session != nil && a.prepared.harness.Capabilities().Resume {
			result.Session = string(*session)
		}
		job.usageFinal = job.usageFinal && result.UsageFinal
		result.UsageFinal = job.usageFinal
	}
	if cause != "" {
		return r.endInterruptedDelivery(a, result, cause)
	}
	if result.Outcome != string(measures.OutcomeDone) {
		return r.endInterruptedDelivery(a, result, "")
	}
	var template *roles.Template
	if job != nil {
		template = a.prepared.role
	} else {
		var err error
		template, err = r.loadRole(a.lease.GetRole())
		if err != nil {
			return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
		}
	}
	resultContext, err := r.attemptResultContext(a)
	if err != nil {
		slog.Warn("invalid lease result context", "attempt", a.lease.GetAttemptId(), "error", err)
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	if err := template.Validate(result.Body, resultContext); err != nil {
		var invalid *roles.Invalid
		if errors.As(err, &invalid) {
			var valid bool
			result, valid = r.screenResult(a, result)
			if !valid {
				return r.refuseWithheldResult(a, result)
			}
			return r.repairOrFailDelivery(a, result, session, usage, invalid)
		}
		slog.Warn("invalid delivery result", "attempt", a.lease.GetAttemptId())
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	var files map[string][]byte
	if len(template.Files()) != 0 {
		var invalid *roles.Invalid
		result, files, invalid = r.screenResultFiles(a, template, result)
		if invalid != nil {
			return r.repairOrFailDelivery(a, result, session, usage, invalid)
		}
		if result.GetOutcome() != string(measures.OutcomeDone) {
			return r.saveEndedAttempt(a, result)
		}
	}
	var worker struct {
		Status string
		Commit struct{ Subject, Body string }
		Need   struct {
			Kind     string
			Commands []string
		}
	}
	if err := json.Unmarshal(result.Body, &worker); err != nil {
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	if worker.Status == "stopped" && worker.Need.Kind == "environment" {
		if len(template.Files()) == 0 {
			var valid bool
			result, valid = r.screenResult(a, result)
			if !valid {
				return r.saveEndedAttempt(a, result)
			}
		}
		if invalid := validateEnvironmentCommands(worker.Need.Commands); invalid != nil {
			return r.repairOrFailDelivery(a, result, session, usage, invalid)
		}
	}
	if job == nil {
		// Adoption validates the answer, including command names, before
		// stopping because it cannot continue mechanical work.
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeStopped, ""))
	}
	switch worker.Status {
	case "workflow":
		return r.finishWorkflow(ctx, a, result)
	case "stopped":
		if worker.Need.Kind == "environment" {
			return r.queueReload(a, result, usage, worker.Need.Commands)
		}
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeStopped, worker.Need.Kind))
	case "met":
		return r.endAttempt(a, result)
	case "handed_back":
		// The attempt and round key keeps one copy on repeat and
		// distinguishes the hand-back from earlier check reports.
		if err := r.recordRoundFilesLocked(a.lease.GetAttemptId(), job.round, files); err != nil {
			return err
		}
		return r.saveEndedAttempt(a, result)
	}
	message, err := field.NewCommitMessage(worker.Commit.Subject, worker.Commit.Body)
	if err != nil {
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	job.result, job.commit = result, message
	job.step = nextCheck
	a.usageLatest = encodeUsage(usage, result.GetUsageSequence())
	if err := r.saveAttempt(a); err != nil {
		return err
	}
	r.enqueue(a)
	return nil
}

func (r *Runner) repairOrFailDelivery(a *attempt, result *apiv1.AttemptResult, session *agent.Session, usage *agent.UsageReport, invalid *roles.Invalid) error {
	job := a.delivery
	if job != nil && !job.repaired && session != nil && a.prepared.harness.Capabilities().Resume {
		// Repair the result before any mechanical check or passing push.
		// The repair is another turn of the same delivery round.
		if err := r.prepareLaunch(a.prepared, invalid.RepairBrief(), session); err == nil {
			job.repaired = true
			job.result = result
			job.step = nextTurn
			a.usageLatest = encodeUsage(usage, result.GetUsageSequence())
			if err := r.saveAttempt(a); err != nil {
				return err
			}
			r.enqueue(a)
			return nil
		}
		return r.endWithCause(a, deliveryResult(result, measures.OutcomeFailed, ""), apitransport.CauseExecution)
	}
	return r.refuseResult(a, result, invalid)
}

type roundFailure struct {
	failing    target.FailingSet
	operation  string
	diagnostic [sha256.Size]byte
}

type checkOutcome struct {
	env       sandbox.Env
	operation string
	report    string
	failed    bool
	failure   roundFailure
	commit    string
	commitErr error
	unitErr   error
}

func (r *Runner) startCheck(ctx context.Context, a *attempt) {
	job := a.delivery
	r.startDeliveryBuild(ctx, a, "check", func(check context.Context) (func() error, error) {
		outcome := r.checkRound(check, a, job.round, job.commit)
		outcome = r.screenRoundReport(a, job.round, outcome)
		if outcome.unitErr != nil {
			return nil, outcome.unitErr
		}
		if check.Err() == nil {
			if err := r.recordRoundFiles(a.lease.GetAttemptId(), job.round, map[string][]byte{apitransport.CheckReportName: []byte(outcome.report)}); err != nil {
				return nil, err
			}
		}
		return func() error { return r.finishCheck(check, a, outcome) }, nil
	})
}

// startDeliveryBuild holds the build slot until the between-turn step ends.
// A unit whose stop is uncertain keeps the slot and checkout until adoption
// sweeps it. finish runs under mu only while the lease is still held.
func (r *Runner) startDeliveryBuild(ctx context.Context, a *attempt, operation string, run func(context.Context) (finish func() error, err error)) {
	step, cancel := context.WithCancel(ctx)
	job := a.delivery
	job.cancelCommand = cancel
	r.held["build"]++
	r.running.Go(func() {
		defer cancel()
		finish, err := run(step)
		r.mu.Lock()
		defer r.mu.Unlock()
		var stopErr *commandStopError
		uncertain := errors.As(err, &stopErr)
		if !uncertain {
			r.held["build"]--
			job.cancelCommand = nil
		}
		if ctx.Err() != nil {
			return
		}
		if r.attempts[a.lease.GetAttemptId()] == a {
			if a.stopRequested && !uncertain {
				err = r.endAttempt(a, deliveryResult(job.result, measures.OutcomeStopped, ""))
			} else if err == nil {
				err = finish()
			}
		} else {
			err = nil
		}
		if err == nil {
			err = r.startWaiting(ctx)
		}
		if err != nil {
			select {
			case r.failures <- fmt.Errorf("%s delivery %s: %w", operation, a.lease.GetAttemptId(), err):
			default:
			}
		}
	})
}

func (r *Runner) finishCheck(ctx context.Context, a *attempt, outcome checkOutcome) error {
	job := a.delivery
	if !outcome.failed {
		if outcome.commitErr != nil {
			slog.Warn("commit delivery", "attempt", a.lease.GetAttemptId(), "error", outcome.commitErr)
			return r.endAttempt(a, deliveryResult(job.result, measures.OutcomeFailed, ""))
		}
		if err := r.finishPassingPush(a, outcome.commit, outcome.env.ID, job.result); err != nil {
			return err
		}
		if a.result.GetOutcome() != string(measures.OutcomeDone) {
			return nil
		}
		// Keep mu until the checkout follows the recorded push. If the
		// runner stops here, the next Prepare still has the edits on disk
		// and aligns the checkout with the head its lease names.
		if err := advanceDeliveryWorktree(ctx, a.lease, a.prepared.worktreeGit, outcome.commit); err != nil {
			slog.Warn("advance delivery checkout", "attempt", a.lease.GetAttemptId(), "err", err)
		}
		return nil
	}

	switch {
	case job.round > 1 && outcome.failure == job.lastFailure:
		return r.endAttempt(a, deliveryResult(job.result, measures.OutcomeStopped, measures.NeedNoProgress))
	case job.round >= int64(a.lease.GetRoundLimit()):
		return r.endAttempt(a, deliveryResult(job.result, measures.OutcomeStopped, measures.NeedRoundLimit))
	}
	job.lastFailure = outcome.failure
	job.reports = append(job.reports, outcome.report)
	p := a.prepared
	p.env = outcome.env
	brief, resume := outcome.report, job.session
	if resume == nil || *resume == "" || !p.harness.Capabilities().Resume {
		brief, resume = deliveryHandover(p.brief, job.reports), nil
	}
	if err := r.prepareLaunch(p, brief, resume); err != nil {
		slog.Warn("prepare delivery fix turn", "attempt", a.lease.GetAttemptId(), "error", err)
		return r.endWithCause(a, deliveryResult(job.result, measures.OutcomeFailed, ""), apitransport.CauseExecution)
	}
	job.round++
	job.repaired = false
	job.step = nextTurn
	r.enqueue(a)
	return nil
}

func deliveryHandover(brief string, reports []string) string {
	var handover strings.Builder
	handover.WriteString(brief)
	handover.WriteString("\n\n## Mechanical handover\n")
	for i, report := range reports {
		fmt.Fprintf(&handover, "\n### Round %d\n\n%s", i+1, report)
	}
	return handover.String()
}

func (r *Runner) checkRound(ctx context.Context, a *attempt, round int64, message field.CommitMessage) checkOutcome {
	lease, p := a.lease, a.prepared
	outcome := checkOutcome{env: p.env}
	couldNotRun := func(operation, detail, log string) checkOutcome {
		outcome.operation = operation
		outcome.failed = true
		outcome.failure.operation = operation + ": " + detail
		diagnostic := r.stableCommandDiagnostic(strings.TrimSpace(log))
		outcome.failure.diagnostic = sha256.Sum256([]byte(diagnostic))
		outcome.report = target.RenderError(operation, log)
		return outcome
	}
	commandFailed := func(operation string, err error) checkOutcome {
		var stop *commandStopError
		if errors.As(err, &stop) {
			outcome.unitErr = err
		}
		return couldNotRun(operation, "command failed", err.Error())
	}
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	suffix := "-" + strconv.FormatInt(round, 10)
	env, failure := r.reloadDeliveryEnvironment(ctx, a, "refresh"+suffix)
	if env.ID != "" {
		outcome.env = env
	}
	if failure != nil {
		outcome.unitErr = failure.unitErr
		return couldNotRun(failure.operation, failure.detail, failure.log)
	}
	for i, command := range lease.GetFix() {
		if _, _, err := r.targetCommand(ctx, lease, sandbox.Check, fmt.Sprintf("fix-%d%s", i+1, suffix), command, nil, env); err != nil {
			return commandFailed("fix", err)
		}
	}
	snapshot, cancelSnapshot := context.WithTimeout(ctx, timeout)
	tree, err := r.worktreeTree(snapshot, p.worktreeGit)
	cancelSnapshot()
	if err != nil {
		return couldNotRun("snapshot", "capture candidate tree", err.Error())
	}
	if err := r.checkDeliveryPaths(ctx, lease, p.role, tree); err != nil {
		return couldNotRun("role paths", "candidate outside allowed paths or policy unavailable", err.Error())
	}
	// A fix can change the shell too. Realise and seed from the tree the
	// authoritative check will see.
	env, err = r.realise(ctx, lease.GetWorkItem(), tree, lease.GetEnvironment().GetShell(), timeout)
	if err != nil {
		failure := realiseFailure(err)
		return couldNotRun(failure.operation, failure.detail, failure.log)
	}
	if err := r.seedItemCache(ctx, lease, env); err != nil {
		return couldNotRun("seed cache", "cache setup failed", err.Error())
	}
	outcome.env = env
	candidate, err := r.commitDelivery(ctx, lease, tree, message)
	if err != nil {
		outcome.commitErr = err
		outcome.operation = "create candidate commit"
		outcome.report = target.RenderError(outcome.operation, err.Error())
		return outcome
	}
	scan, cancelScan := context.WithTimeout(ctx, timeout)
	listing, err := r.scanCandidate(scan, a, lease.GetStartHead(), candidate)
	cancelScan()
	if err != nil {
		// Deliberate duplication: screenRoundReport in signin.go also renders
		// a credential scan error and hashes it for no_progress. Share a
		// constructor if a third round scan needs the same failure identity
		// and report.
		return couldNotRun("credential scan", "scan failed", err.Error())
	}
	if listing != "" {
		return couldNotRun("credential scan", "model sign-in value in change", listing)
	}
	report, operation, logs, checkErr := r.checkCandidate(ctx, lease, "check"+suffix, env, candidate)
	var stop *commandStopError
	if errors.As(checkErr, &stop) {
		return commandFailed(operation, checkErr)
	}
	name := apitransport.CheckLogName(round)
	out := r.layout.outDir(lease.GetWorkItem(), lease.GetAttemptId())
	if err := publishCheckLog(out, name, logs); err != nil {
		return couldNotRun("save check log", "write failed", err.Error())
	}
	if checkErr != nil {
		tail := commandLogTail(filepath.Join(out, name))
		return couldNotRun(operation, "check could not report", tail+"\n"+checkErr.Error())
	}
	outcome.operation = operation
	outcome.report = report.Render(sandboxlayout.OutDir + "/" + name)
	outcome.failed = !report.Passed
	outcome.failure.failing = report.Failing()
	if report.Passed {
		outcome.commit = candidate
	}
	return outcome
}

// checkDeliveryPaths compares the tree that would be committed (including
// mechanical fixes) to the lease's starting head. Only the configuration
// commit named by the lease may define the role's path classes.
func (r *Runner) checkDeliveryPaths(ctx context.Context, lease *apiv1.Lease, role *roles.Template, tree string) error {
	if role.Paths == nil {
		return nil
	}
	call, cancel := context.WithTimeout(ctx, time.Duration(lease.GetCommandTimeoutMillis())*time.Millisecond)
	defer cancel()
	allowed, err := r.rolePathGlobs(call, lease, role)
	if err != nil {
		return err
	}
	changes, err := r.candidateChanges(call, lease.GetStartHead(), tree)
	if err != nil {
		return err
	}
	for _, change := range changes {
		if !target.MatchPath(allowed, change.Path) {
			return fmt.Errorf("role %s may not change %q", role.Role, change.Path)
		}
	}
	return nil
}

// rolePathGlobs resolves classes from the lease's pinned configuration.
func (r *Runner) rolePathGlobs(ctx context.Context, lease *apiv1.Lease, role *roles.Template) ([]string, error) {
	commit := lease.GetConfigCommit()
	if !gitdiff.IsObjectID(commit) {
		return nil, fmt.Errorf("invalid configuration commit %q", commit)
	}
	data, err := runGitRawInput(ctx, nil, nil, "--git-dir", r.layout.mirror(), "show", commit+":"+target.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("read role path configuration: %w", err)
	}
	cfg, err := target.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("parse role path configuration: %w", err)
	}
	var allowed []string
	for _, class := range role.Paths {
		globs, ok := cfg.Paths[class]
		if !ok {
			return nil, fmt.Errorf("role %s requires undefined path class %q", role.Role, class)
		}
		allowed = append(allowed, globs...)
	}
	return allowed, nil
}

func (r *Runner) candidateChanges(ctx context.Context, head, tree string) ([]gitdiff.Change, error) {
	changes, err := gitdiff.Changes(func(args ...string) ([]byte, error) {
		return runGitRawInput(ctx, nil, nil, append([]string{"--git-dir", r.layout.mirror()}, args...)...)
	}, head, tree)
	if err != nil {
		return nil, fmt.Errorf("read candidate paths: %w", err)
	}
	return changes, nil
}

// checkCandidate runs the authoritative check and a targeted rerun for known flakes.
func (r *Runner) checkCandidate(ctx context.Context, lease *apiv1.Lease, op string, env sandbox.Env, candidate string) (target.CheckReport, string, []string, error) {
	report, spec, checkErr := r.runCheck(ctx, lease, op, nil, env, candidate)
	operation := "check"
	logs := []string{spec.Stderr}
	if checkErr == nil && !report.Passed {
		input, err := r.flakeInput(ctx, lease, report.Failures)
		if err != nil {
			operation, checkErr = "read flakes", err
		} else if len(input) != 0 {
			rerun, rerunSpec, err := r.runCheck(ctx, lease, op+"-rerun", input, env, candidate)
			logs = append(logs, rerunSpec.Stderr)
			if err != nil {
				operation, checkErr = "check rerun", err
			} else {
				report = report.WithRerun(rerun, input)
			}
		}
	}
	return report, operation, logs, checkErr
}

type checkDependenciesError struct{ cause error }

func (e *checkDependenciesError) Error() string { return e.cause.Error() }
func (e *checkDependenciesError) Unwrap() error { return e.cause }

func (r *Runner) runCheck(ctx context.Context, lease *apiv1.Lease, operation string, only []string, env sandbox.Env, candidate string) (target.CheckReport, unitSpec, error) {
	worktree, cleanup, err := r.checkWorktree(ctx, lease, candidate)
	if err != nil {
		return target.CheckReport{}, unitSpec{}, err
	}
	var input []byte
	if len(only) != 0 {
		input, _ = json.Marshal(struct {
			Only []string `json:"only"`
		}{Only: only})
	}
	var stop *commandStopError
	defer func() {
		if !errors.As(err, &stop) {
			cleanup()
		}
	}()
	var spec unitSpec
	spec, err = r.fetchCheckDependencies(ctx, lease, operation, env, worktree, candidate)
	if err != nil {
		return target.CheckReport{}, spec, &checkDependenciesError{cause: err}
	}
	state, spec, err := r.targetCommandIn(ctx, lease, sandbox.Check, operation, lease.GetCheck(), input, env, worktree)
	if err != nil {
		return target.CheckReport{}, spec, err
	}
	report, err := r.readCheckReport(ctx, lease, state, spec.Stdout, candidate, target.MaxCommandDocumentBytes)
	return report, spec, err
}

func (r *Runner) readCheckReport(ctx context.Context, lease *apiv1.Lease, state unitState, stdout, source string, maxBytes int) (target.CheckReport, error) {
	if state.TimedOut {
		return target.CheckReport{}, errors.New("command timed out")
	}
	if state.Failed && state.ExitStatus == 0 {
		return target.CheckReport{}, errors.New("check did not exit normally")
	}
	if maxBytes <= 0 {
		return target.CheckReport{}, errors.New("check report requires a positive byte limit")
	}
	output, err := readRegularFileLimit(stdout, maxBytes)
	if err != nil {
		return target.CheckReport{}, fmt.Errorf("check report: %w", err)
	}
	inspect, cancel := context.WithTimeout(ctx, time.Duration(lease.GetCommandTimeoutMillis())*time.Millisecond)
	defer cancel()
	report, err := target.ParseCheckReport(output, state.ExitStatus, func(path string) (int, bool) {
		return r.treeLineCount(inspect, source, path)
	})
	if err := inspect.Err(); err != nil {
		return target.CheckReport{}, err
	}
	return report, err
}

// treeLineCount uses the recorded source for locations because setup and the
// command can both change the checkout. Only regular files have lines.
func (r *Runner) treeLineCount(ctx context.Context, source, path string) (int, bool) {
	mirror := r.layout.mirror()
	entry, err := runGit(ctx, "--git-dir", mirror, "--literal-pathspecs", "ls-tree",
		"--format=%(objectmode) %(objectname)", source, "--", path)
	if err != nil {
		return 0, false
	}
	mode, object, _ := strings.Cut(entry, " ")
	if !gitdiff.RegularFileMode(mode) {
		return 0, false
	}
	var count lineCounter
	if err := runGitOutput(ctx, nil, nil, &count, "--git-dir", mirror, "cat-file", "blob", object); err != nil {
		return 0, false
	}
	if count.unterminated {
		count.newlines++
	}
	return count.newlines, true
}

// lineCounter streams a blob and remembers whether its final line ends in a
// newline. A line can span any number of writes.
type lineCounter struct {
	newlines     int
	unterminated bool
}

func (c *lineCounter) Write(data []byte) (int, error) {
	if len(data) != 0 {
		c.newlines += bytes.Count(data, []byte{'\n'})
		c.unterminated = data[len(data)-1] != '\n'
	}
	return len(data), nil
}

// fetchCheckDependencies runs the target's declared setup in each fresh
// checkout. Restore tracked files after Fetch and verify the resulting source
// still matches the candidate. Ignored dependency outputs stay available.
func (r *Runner) fetchCheckDependencies(ctx context.Context, lease *apiv1.Lease, operation string, env sandbox.Env, worktree, candidate string) (unitSpec, error) {
	if len(lease.GetPrepare().GetArgs()) == 0 && len(lease.GetRefresh().GetArgs()) == 0 {
		return unitSpec{}, nil
	}
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	inspect, cancel := context.WithTimeout(ctx, timeout)
	gitArgs, err := r.worktreeGitArgs(inspect, worktree)
	cancel()
	if err != nil {
		return unitSpec{}, err
	}
	for _, step := range []struct {
		name    string
		command *apiv1.Command
	}{{"prepare", lease.GetPrepare()}, {"refresh", lease.GetRefresh()}} {
		if len(step.command.GetArgs()) == 0 {
			continue
		}
		state, spec, err := r.targetCommandIn(ctx, lease, sandbox.Fetch, operation+"-"+step.name, step.command, nil, env, worktree)
		if err != nil {
			return spec, fmt.Errorf("%s check dependencies: %w", step.name, err)
		}
		if state.Failed || state.ExitStatus != 0 {
			return spec, fmt.Errorf("%s check dependencies exited with status %d", step.name, state.ExitStatus)
		}
	}
	restore, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Restoring the same candidate again leaves its source unchanged.
	if _, err := runGit(restore, append(slices.Clone(gitArgs), "restore", "--source="+candidate, "--worktree", "--", ".")...); err != nil {
		return unitSpec{}, err
	}
	tree, err := r.worktreeTree(restore, gitArgs)
	if err != nil {
		return unitSpec{}, err
	}
	want, err := r.commitTree(restore, candidate)
	if err != nil {
		return unitSpec{}, err
	}
	if tree != want {
		const message = "dependency setup left source files outside the candidate tree"
		const pathLimit = 20
		listing, err := gitdiff.Paths(func(args ...string) ([]byte, error) {
			return runGitRawInput(restore, nil, nil, append(slices.Clone(gitArgs), args...)...)
		}, want, tree)
		if err != nil {
			return unitSpec{}, errors.Join(errors.New(message), err)
		}
		var paths []string
		for _, path := range listing[:min(len(listing), pathLimit)] {
			paths = append(paths, strconv.Quote(path))
		}
		if more := len(listing) - pathLimit; more > 0 {
			paths = append(paths, fmt.Sprintf("and %d more", more))
		}
		return unitSpec{}, fmt.Errorf("%s: %s", message, strings.Join(paths, ", "))
	}
	return unitSpec{}, nil
}

// checkWorktree gives each check (including a rerun) a fresh index and files
// from the candidate. Writes by the check stay in its private checkout.
func (r *Runner) checkWorktree(ctx context.Context, lease *apiv1.Lease, candidate string) (string, func(), error) {
	if err := os.MkdirAll(r.layout.envTemp(), 0o700); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(r.layout.envTemp(), checkWorktreePrefix)
	if err != nil {
		return "", nil, err
	}
	worktree := filepath.Join(dir, "src")
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	cleanup := func() {
		if err := r.layout.remove(dir); err != nil {
			slog.Warn("release check checkout", "path", dir, "error", err)
			return
		}
		r.layout.pruneReleasedWorktrees(context.WithoutCancel(ctx))
	}
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	unlock, err := r.layout.lock(call)
	if err == nil {
		_, err = r.layout.linkWorktree(call, worktree, candidate)
		unlock()
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return worktree, cleanup, nil
}

func (r *Runner) flakeInput(ctx context.Context, lease *apiv1.Lease, failures []target.Failure) ([]string, error) {
	path, commit := lease.GetFlakes(), lease.GetConfigCommit()
	if path == "" || len(failures) == 0 {
		return nil, nil
	}
	if !gitdiff.IsObjectID(commit) {
		return nil, fmt.Errorf("invalid configuration commit %q", commit)
	}
	call, cancel := context.WithTimeout(ctx, time.Duration(lease.GetCommandTimeoutMillis())*time.Millisecond)
	defer cancel()
	var list string
	if err := retryObservation(call, func() error {
		args := []string{"--git-dir", r.layout.mirror(), "--literal-pathspecs"}
		entry, err := runGit(call, append(slices.Clone(args), "ls-tree", "-z", commit+"^{commit}", "--", path)...)
		if err != nil || entry == "" {
			return err
		}
		list, err = runGit(call, append(args, "show", commit+":"+path)...)
		return err
	}); err != nil {
		return nil, err
	}
	known := make(map[string]bool)
	for line := range strings.SplitSeq(list, "\n") {
		known[strings.TrimSpace(line)] = true
	}
	var only []string
	for _, failure := range failures {
		if known[failure.Name] {
			only = append(only, failure.Name)
		}
	}
	return slices.Compact(only), nil
}

// Exclude runner-generated temporary names from the identity of an error.
// Keep the actual tool diagnostic, including target paths.
func (r *Runner) stableCommandDiagnostic(diagnostic string) string {
	for _, prefix := range []string{filepath.Join(r.layout.envTemp(), ".src-"), filepath.Join(r.layout.envTemp(), checkWorktreePrefix)} {
		name := regexp.MustCompile(regexp.QuoteMeta(prefix) + `[0-9]+`)
		diagnostic = name.ReplaceAllLiteralString(diagnostic, prefix+"<temporary>")
	}
	return diagnostic
}

// Deliberate duplication: logTail in kindling/internal/control/mainci.go also
// bounds failure logs. Share the tailing code if both callers can use the same
// streaming input and size limits while rendering for their own audiences.
func commandLogTail(path string) string {
	lines, _ := readCommandLogTail(path, false)
	return strings.Join(lines, "\n")
}

func readCommandLogTail(path string, keepBlankLines bool) (lines []string, truncated bool) {
	file, err := openRegularFile(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	skipped := max(0, info.Size()-logKeepBytes)
	if _, err := file.Seek(skipped, io.SeekStart); err != nil {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, logKeepBytes))
	if err != nil || len(data) == 0 {
		return nil, skipped != 0
	}
	tail := strings.TrimSuffix(string(data), "\n")
	if !keepBlankLines {
		tail = strings.TrimRight(tail, "\n")
	}
	lines = strings.Split(tail, "\n")
	if extra := len(lines) - logTailLines; extra > 0 {
		return lines[extra:], true
	}
	return lines, skipped != 0
}

func publishCheckLog(out, name string, logs []string) error {
	return publishOutputFile(out, name, func(w io.Writer) error {
		for _, log := range logs {
			if log == "" {
				continue
			}
			file, err := os.Open(log)
			if err != nil {
				return err
			}
			_, err = io.Copy(w, file)
			if err := errors.Join(err, file.Close()); err != nil {
				return err
			}
		}
		return nil
	})
}

func publishOutputFile(out, name string, write func(io.Writer) error) error {
	temp, err := os.CreateTemp(filepath.Dir(out), ".output-")
	if err != nil {
		return err
	}
	defer func() {
		_ = temp.Close()
		_ = os.Remove(temp.Name())
	}()
	if err := write(temp); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	// A repeat replaces the same round's log or lease input without following
	// a symlink at the destination in the agent's writable output folder.
	return os.Rename(temp.Name(), filepath.Join(out, name))
}

const (
	runnerCommitName  = "seter-runner"
	runnerCommitEmail = runnerCommitName + "@localhost"
)

// Deliberate duplication: commitMessage in kindling/internal/control/message.go
// also appends a trailer paragraph to an implementer's message. Share assembly
// when both callers can use the same body wrapping and supply their own trailer.
func (r *Runner) commitDelivery(ctx context.Context, lease *apiv1.Lease, tree string, message field.CommitMessage) (string, error) {
	call, cancel := context.WithTimeout(ctx, time.Duration(lease.GetCommandTimeoutMillis())*time.Millisecond)
	defer cancel()
	trailer := "Attempt-Id: " + lease.GetAttemptId()
	finished := message.Subject() + "\n\n" + strings.TrimRight(message.Body(), "\n") + "\n\n" + trailer + "\n"
	if err := verifyDeliveryTrailers(call, r.layout.mirror(), finished, trailer); err != nil {
		return "", err
	}
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME="+runnerCommitName, "GIT_AUTHOR_EMAIL="+runnerCommitEmail,
		"GIT_COMMITTER_NAME="+runnerCommitName, "GIT_COMMITTER_EMAIL="+runnerCommitEmail)
	return runGitInput(call, env, strings.NewReader(finished),
		"--git-dir", r.layout.mirror(), "-c", "commit.gpgsign=false",
		"commit-tree", tree, "-p", lease.GetStartHead(), "-F", "-")
}

func advanceDeliveryWorktree(ctx context.Context, lease *apiv1.Lease, worktreeGit []string, commit string) error {
	call, cancel := context.WithTimeout(ctx, time.Duration(lease.GetCommandTimeoutMillis())*time.Millisecond)
	defer cancel()
	// A repeat sets both HEAD and the index to the same checked commit.
	// Mixed reset keeps the worker's files, including any ignored outputs.
	_, err := runGit(call, append(slices.Clone(worktreeGit), "reset", "--mixed", "--no-refresh", commit)...)
	return err
}

// Deliberate duplication: hasTrailer in field/commit.go also rejects
// worker-supplied trailers. This check uses Git on the assembled message.
// Share a check if field validation can use Git on that same input.
func verifyDeliveryTrailers(ctx context.Context, gitDir, message, trailer string) error {
	parsed, err := runGitInput(ctx, nil, strings.NewReader(message), "--git-dir", gitDir, "interpret-trailers", "--parse", "--no-divider")
	if err != nil {
		return err
	}
	if parsed != trailer {
		return errors.New("commit message has unexpected trailers")
	}
	return nil
}
