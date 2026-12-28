package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"unicode"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

const deliveryReloadLimit = 2

var shellCommandName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)

type environmentRequest struct {
	commands []string
	body     []byte
}

// A turn replayed by adoption, or stopped by a runner limit, cannot request
// another step. Screen its result before discarding an environment request
// so the terminal stop cannot be mistaken for a typed prerequisite.
func (r *Runner) endInterruptedDelivery(a *attempt, result *apiv1.AttemptResult, cause apitransport.TerminalCause) error {
	result, valid := r.screenEndedResult(a, result)
	if valid {
		dropEnvironmentRequest(result)
	}
	if cause != "" {
		return r.saveEndedReport(a, result, apitransport.TerminalReport{Cause: cause})
	}
	return r.saveEndedAttempt(a, result)
}

// dropEnvironmentRequest removes the answer of a stopped result that asks for
// an environment change, which no reload can now serve.
func dropEnvironmentRequest(result *apiv1.AttemptResult) {
	if result.GetOutcome() != string(measures.OutcomeStopped) {
		return
	}
	var worker struct {
		Status string
		Need   struct{ Kind string }
	}
	if json.Unmarshal(result.GetBody(), &worker) == nil && worker.Status == "stopped" && worker.Need.Kind == "environment" {
		result.Body = nil
	}
}

func validateEnvironmentCommands(commands []string) *roles.Invalid {
	var invalid roles.Invalid
	for i, name := range commands {
		if !shellCommandName.MatchString(name) {
			invalid.Problems = append(invalid.Problems, roles.Problem{
				Path: fmt.Sprintf("need.commands[%d]", i), Message: "must be a bare executable name",
			})
		}
	}
	if len(invalid.Problems) != 0 {
		return &invalid
	}
	return nil
}

// queueReload schedules a shell reload for validated command names.
func (r *Runner) queueReload(a *attempt, result *apiv1.AttemptResult, usage *agent.UsageReport, commands []string) error {
	job := a.delivery
	// Keep the turn's usage for cancellation without reporting its environment
	// request as a terminal stop. The original fields are used only to build
	// a role-valid prerequisite if a reload exhausts the allowance.
	job.result = deliveryResult(result, measures.OutcomeFailed, "")
	job.result.Body = nil
	job.reload = environmentRequest{commands: commands, body: result.GetBody()}
	if job.reloads >= deliveryReloadLimit {
		var report strings.Builder
		report.WriteString("## Shell reload allowance spent\n\n")
		for _, name := range commands {
			fmt.Fprintf(&report, "- %s: not verified (reload allowance spent)\n", name)
		}
		report.WriteByte('\n')
		report.WriteString(job.lastReloadReport)
		runes := []rune(report.String())
		return r.finishReloadPrerequisite(a, string(runes[:min(len(runes), field.ProseCap)]))
	}
	job.step = nextReload
	a.usageLatest = encodeUsage(usage, result.GetUsageSequence())
	if err := r.saveAttempt(a); err != nil {
		return err
	}
	r.enqueue(a)
	return nil
}

func (r *Runner) startReload(ctx context.Context, a *attempt) {
	job := a.delivery
	job.reloads++
	r.startDeliveryBuild(ctx, a, "reload", func(step context.Context) (func() error, error) {
		env, failure := r.reloadDeliveryEnvironment(step, a, fmt.Sprintf("refresh-reload-%d", job.reloads))
		if failure != nil && failure.unitErr != nil {
			return nil, failure.unitErr
		}
		return func() error { return r.finishReload(a, env, failure) }, nil
	})
}

func (r *Runner) finishReload(a *attempt, env sandbox.Env, failure *deliveryEnvironmentFailure) error {
	job, p := a.delivery, a.prepared
	var report strings.Builder
	fmt.Fprintf(&report, "## Shell reload %d of %d\n\n", job.reloads, deliveryReloadLimit)
	missing := false
	for _, name := range job.reload.commands {
		if env.ID != "" && env.HasExecutable(name) {
			fmt.Fprintf(&report, "- %s: provided\n", name)
		} else {
			fmt.Fprintf(&report, "- %s: missing\n", name)
			missing = true
		}
	}
	if failure != nil {
		diagnostic := target.RenderError(failure.operation, failure.log)
		diagnostic = strings.Map(func(ch rune) rune {
			if unicode.IsControl(ch) && ch != '\n' && ch != '\t' {
				return -1
			}
			return ch
		}, diagnostic)
		_, valid := r.screenResult(a, &apiv1.AttemptResult{EnvironmentError: diagnostic})
		if !valid {
			diagnostic = "The shell reload diagnostic was withheld by credential screening.\n"
		}
		if env.ID == "" {
			report.WriteString("\nThe runner kept the previous shell. Commands could not be verified in the requested shell.\n")
		}
		report.WriteByte('\n')
		// The bounded command list fits in the prerequisite's prose field.
		// Keep the end of the diagnostic in the space left over.
		room := field.ProseCap - report.Len()
		runes := []rune(diagnostic)
		report.WriteString(string(runes[max(0, len(runes)-room):]))
	}
	job.lastReloadReport = report.String()
	if missing && job.reloads == deliveryReloadLimit {
		return r.finishReloadPrerequisite(a, job.lastReloadReport)
	}
	if env.ID != "" {
		p.env = env
	}
	brief, resume := job.lastReloadReport, job.session
	if resume == nil || *resume == "" || !p.harness.Capabilities().Resume {
		brief, resume = deliveryHandover(p.brief, job.reports)+"\n\n"+brief, nil
	}
	if err := r.prepareLaunch(p, brief, resume); err != nil {
		slog.Warn("prepare delivery after shell reload", "attempt", a.lease.GetAttemptId(), "error", err)
		return r.endWithCause(a, job.result, apitransport.CauseExecution)
	}
	job.reload = environmentRequest{}
	job.step = nextTurn
	r.enqueue(a)
	return nil
}

func (r *Runner) finishReloadPrerequisite(a *attempt, report string) error {
	job := a.delivery
	var body map[string]any
	if err := json.Unmarshal(job.reload.body, &body); err != nil {
		return err
	}
	// Prerequisites carry the command list and diagnostic in their prose
	// fields. No issue is known, so the WorkItem can route the stop to triage.
	need := body["need"].(map[string]any) // The originating role already validated this group.
	need["kind"] = "prerequisite"
	need["missing"] = "The development shell is missing requested tools"
	need["blocks"] = report
	need["why"] = "The delivery attempt spent its shell reload allowance with requested commands unavailable."
	need["issue"], need["commands"] = nil, nil
	result := deliveryResult(job.result, measures.OutcomeStopped, "prerequisite")
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	result.Body = encoded
	resultContext, err := r.attemptResultContext(a)
	if err != nil {
		return err
	}
	if err := a.prepared.role.Validate(result.Body, resultContext); err != nil {
		return err
	}
	return r.endAttempt(a, result)
}

type deliveryEnvironmentFailure struct {
	operation, detail, log string
	unitErr                error
}

func realiseFailure(err error) *deliveryEnvironmentFailure {
	var evaluation *envError
	if errors.As(err, &evaluation) {
		return &deliveryEnvironmentFailure{operation: "reload", detail: "environment evaluation failed", log: evaluation.log}
	}
	return &deliveryEnvironmentFailure{operation: "reload", detail: "environment setup failed", log: err.Error()}
}

func (r *Runner) reloadDeliveryEnvironment(ctx context.Context, a *attempt, refreshName string) (sandbox.Env, *deliveryEnvironmentFailure) {
	lease := a.lease
	env, err := r.reload(ctx, lease, a.prepared.worktreeGit)
	if err != nil {
		return sandbox.Env{}, realiseFailure(err)
	}
	if err := r.seedItemCache(ctx, lease, env); err != nil {
		return sandbox.Env{}, &deliveryEnvironmentFailure{operation: "seed cache", detail: "cache setup failed", log: err.Error()}
	}
	if command := lease.GetRefresh(); len(command.GetArgs()) != 0 {
		state, spec, err := r.targetCommand(ctx, lease, sandbox.Fetch, refreshName, command, nil, env)
		if err != nil {
			failure := &deliveryEnvironmentFailure{operation: "refresh", detail: "command failed", log: err.Error()}
			var stop *commandStopError
			if errors.As(err, &stop) {
				failure.unitErr = err
			}
			return env, failure
		}
		if state.Failed || state.ExitStatus != 0 {
			return env, &deliveryEnvironmentFailure{operation: "refresh", detail: fmt.Sprint(state.ExitStatus), log: commandLogTail(spec.Stderr)}
		}
	}
	return env, nil
}
