package control

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// The diagnoser's result is the part of a Triage that its actions use, so
// unblock carries out either role's decision.
//
// Deliberate duplication: triagerSchema states the same fields. A shared
// schema would offer this role the replanning fields that it may not use. Join
// them if the diagnoser gains those actions.
var diagnoserSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["action", "reason", "title", "body", "blocked_by", "release_dependants", "defect", "guidance", "kindling_change", "summary", "why", "do", "category"],
  "properties": {
    "action": {"type": "string", "enum": ["retry", "existing", "task", "design", "maintainer"]},
    "reason": {"type": "string"},
    "title": {"type": "string"},
    "body": {"type": "string"},
    "blocked_by": {"type": "array", "items": {"type": "integer"}, "description": "For existing, the open issues that fix the cause. For task or design, the open prerequisites of the filed issue. Otherwise empty."},
    "release_dependants": {"type": "array", "items": {"type": "integer"}, "description": "For existing, the open dependants of this issue whose need has already merged. Otherwise empty."},
    "defect": {"type": "string", "enum": ["none", "merged", "fails_check"]},
    "guidance": {"type": "string"},
    "kindling_change": {"type": "boolean"},
    "summary": {"type": "string"},
    "why": {"type": "string"},
    "do": {"type": "string"},
    "category": {"type": "string", "enum": [STATEMENT_CATEGORIES]}
  }
}`, "STATEMENT_CATEGORIES", `"", "`+strings.Join(statementCategories, `", "`)+`"`))

const (
	diagnosisStreams   = 4
	diagnosisStreamCap = 256 << 10
)

// diagnosable reports whether a stop for cause is diagnosed before it becomes
// Action needed. An issue gets one diagnosis between releases and the chain of
// issues filed to unblock one another is bounded as triage's is, so a wrong
// diagnosis still reaches the maintainer.
func (s *Kindling) diagnosable(o observed, cause string) bool {
	if o.ledger.ceilingTriage() != nil || o.ledger.ceilingRemainder() != nil {
		return false
	}
	if _, ok := s.config().Roles[config.RoleDiagnoser]; !ok {
		return false
	}
	if d, _ := o.ledger.lastDiagnosis(); d != nil && d.Purpose == purposeCeilingDiagnosis {
		return false
	}
	switch cause {
	case causeHarness:
		if o.spend.outcome == issues.AtCeiling {
			return false
		}
	}
	// No model overrules an attempt's maintainer need or another cause that
	// has its own path.
	if ownsPath(cause) {
		return false
	}
	// A deferral would abandon a closure that is part way through.
	if closure, _ := o.pendingClosure(); closure != nil {
		return false
	}
	return o.issue.State == "open" && o.generation < maxTriageGeneration &&
		o.ledger.runsSinceRelease(config.RoleDiagnoser) == 0
}

// diagnosed reports whether the ledger ends with a diagnosis to carry out.
func (l Ledger) diagnosed() bool {
	last := l.last()
	return last != nil && last.Role == config.RoleDiagnoser && last.Outcome == outcomeDone && last.Triage != nil && last.Statement != nil && last.Triage.Action != diagnosisScope
}

// withoutSpentDiagnosis drops a final diagnosis that reached a scope conclusion,
// decided nothing or could not be carried out. This exposes the original stop.
// The full ledger still counts the diagnosis and gives restricted triage the
// scope conclusion through scopeDiagnosis.
func (l Ledger) withoutSpentDiagnosis() Ledger {
	end := l.lastIndex()
	if end >= 0 && l.Attempts[end].Outcome == outcomeRefused {
		end = Ledger{Attempts: l.Attempts[:end]}.lastIndex()
	} else if l.diagnosed() {
		return l
	}
	if end >= 0 && l.Attempts[end].Role == config.RoleDiagnoser {
		l.Attempts = l.Attempts[:end]
	}
	return l
}

// lastDiagnosis returns the diagnosis since the last release, and why kindling
// refused it when it did.
func (l Ledger) lastDiagnosis() (diagnosis *Attempt, refused string) {
	attempts := l.sinceRelease()
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Role != config.RoleDiagnoser || !attempts[i].class().active(kindJudge) && attempts[i].Purpose != purposeCeilingDiagnosis {
			continue
		}
		if i+1 < len(attempts) && attempts[i+1].Outcome == outcomeRefused {
			refused = attempts[i+1].Detail
		}
		return &attempts[i], refused
	}
	return nil, ""
}

// awaitsDiagnosedFix reports whether the issue last stopped for the blockers
// its diagnosis linked.
func (l Ledger) awaitsDiagnosedFix() bool {
	grant := l.lastGrant()
	if grant == nil || grant.Outcome != outcomeDeferred {
		return false
	}
	d, _ := l.lastDiagnosis()
	return d != nil && d.Outcome == outcomeDone
}

// awaitsDiagnosedReview keeps the recovery review pending through mechanical
// rebase attempts (even failed ones), risk judgments and architectural review
// of rewritten heads, and attempts on the same head or its rewrite in the same
// plan that produced no full review verdict. The harness failure limit still
// bounds retries.
func (l Ledger) awaitsDiagnosedReview(head string, planStarted time.Time) bool {
	current := l.current()
	for _, a := range current {
		if a.class().operatorStopped {
			continue
		}
		if a.Role == roleKindling && a.Outcome == outcomeRebased ||
			a.Role == config.RoleResolver || a.Role == config.RoleFixer ||
			a.Role == config.RoleRiskJudge && l.rebasedTo(a.Head) {
			continue
		}
		if (a.Head != head && !l.rewriteOf(head, a.Head)) || !a.PlanStarted.Equal(planStarted) {
			return false
		}
		// A resolver's rewrite may require renewed architectural evidence
		// before the correctness review can run.
		if (a.Role == config.RoleScout || a.Role == config.RoleArchitecture) && l.rebasedTo(a.Head) {
			continue
		}
		// A recheck decides nothing about the rejection and never ends the
		// recovery. A recheck without a matching carried review must not put
		// the stale rejection back in force.
		if a.Role == config.RoleRechecker && a.class().active(kindJudge) {
			continue
		}
		if (!reviews(a.Role) && a.Role != config.RoleChecker) ||
			(!harnessFailure(a.Outcome) && a.Outcome != outcomeLowRisk) {
			return false
		}
	}
	// Inspect the grant before these attempts without changing the meaning
	// of lastGrant for blocker and rebuild observation.
	return (Ledger{Attempts: l.Attempts[:len(l.Attempts)-len(current)]}).awaitsDiagnosedFix()
}

func diagnosed(o observed) action {
	last := o.ledger.last()
	t := last.Triage
	if t.Action != triageMaintainer {
		return action{kind: actUnblock, reason: "diagnosed: " + t.Reason}
	}
	st := maintainerStatement(*last.Statement, t)
	st.Blocks = t.Reason + "\n\nKindling stopped because: " + st.Blocks
	return action{kind: actEscalate, reason: "diagnosed: " + t.Reason, statement: &st}
}

// diagnoseJob asks why kindling is about to hand the issue over. Any failure
// is recorded as a spent diagnosis, so the issue is handed over rather than
// retried by a kindling that may be what is broken.
type diagnoseJob struct {
	cfg    func() *config.Config
	base   func() string
	family func(profile string) string
	facts  diagnosisFacts
}

// diagnosisFacts is what the diagnoser is told of the stop.
type diagnosisFacts interface {
	stopStreams(n int) (map[string]string, error)
	diagnosisBrief(ctx context.Context, o observed, st Statement, files map[string]string) (string, error)
}

// diagnoseOrder is the stop the loop would otherwise raise.
type diagnoseOrder struct {
	stop    Statement
	ceiling *ceilingDiagnosis // set when the stop is the spend ceiling
}

func (j *diagnoseJob) with(o diagnoseOrder) modelJob { return diagnoseWork{j, o} }

type diagnoseWork struct {
	*diagnoseJob
	diagnoseOrder
}

func (j diagnoseWork) run(ctx context.Context, c jobContext, o observed) (jobUpdate, error) {
	rec := Attempt{Role: config.RoleDiagnoser, Started: time.Now(), Statement: &j.stop}
	if j.ceiling != nil {
		rec.Purpose, rec.CeilingDiagnosis = purposeCeilingDiagnosis, j.ceiling
	}
	// The attempt that stopped may have met a broken harness, so prefer the other.
	var stopped *string
	for _, a := range o.ledger.Attempts {
		if a.Profile != "" {
			stopped = &a.Profile
		}
	}
	profile, err := shared.SelectIndependent(j.cfg().Roles[config.RoleDiagnoser].Profiles, stopped, "", j.family)
	if err != nil {
		if j.ceiling == nil {
			return nil, err
		}
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
		return completed{rec}, nil
	}
	rec.Profile = profile

	t, err := j.decide(ctx, c, o, &rec)
	switch {
	case stopping(ctx, err):
		return nil, err
	case err != nil:
		rec.Outcome, rec.Detail = outcomeFailed, err.Error()
	case t != nil:
		rec.Outcome, rec.Detail, rec.Triage = outcomeDone, t.Action+": "+t.Reason, t
	}
	return completed{rec}, nil
}

// decide returns the decision, or nil with the outcome recorded on rec when
// the attempt ended without a result.
func (j diagnoseWork) decide(ctx context.Context, c jobContext, o observed, rec *Attempt) (*Triage, error) {
	files, err := j.facts.stopStreams(o.issue.Number)
	if err != nil {
		return nil, err
	}
	work, err := c.open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	turn := jobTurn{files: files}
	if turn.text, err = j.facts.diagnosisBrief(ctx, o, j.stop, files); err != nil {
		return nil, err
	}
	if j.ceiling != nil {
		turn.text += ceilingDiagnosisBrief(o, *j.ceiling)
		if turn.schema, err = ceilingDiagnoserSchema(); err != nil {
			return nil, err
		}
	}

	var reply jobReply
	err = c.withSlot(ctx, func(slot jobSlot) (err error) {
		reply, err = slot.ask(ctx, work, rec, turn)
		return err
	})
	if err != nil {
		return nil, err
	}
	if reply.outcome != "" {
		rec.Outcome, rec.Detail = reply.outcome, reply.detail
		return nil, nil
	}
	var t Triage
	if err := json.Unmarshal(reply.result, &t); err != nil {
		return nil, fmt.Errorf("result does not match the schema: %w", err)
	}
	if rec.CeilingDiagnosis != nil {
		if err := rec.CeilingDiagnosis.readResult(o, t, reply.result); err != nil {
			return nil, err
		}
		return &t, nil
	}
	if !slices.Contains([]string{triageRetry, triageExisting, triageTask, triageDesign, triageMaintainer}, t.Action) {
		return nil, fmt.Errorf("the diagnosis returned the unknown action %q", t.Action)
	}
	return &t, nil
}

// requirementCheckout supplies the default branch read-only and leaves the
// author's worktree and kept state alone.
func (s *Kindling) requirementCheckout(ctx context.Context, j *job) (string, sandbox.Env, error) {
	if err := s.ws.Sync(ctx); err != nil {
		return "", sandbox.Env{}, err
	}
	work, err := s.ws.CheckoutBase(ctx, j.issue, s.defaultRef())
	if err != nil {
		return "", sandbox.Env{}, err
	}
	env, report, err := s.loadEnv(ctx, j, work, false)
	if err == nil && report != "" {
		err = fmt.Errorf("judge development shell: %s", report)
	}
	return work, env, err
}

// stopStreams returns the ends of the issue's latest attempt streams with
// their standard errors, by file name.
func (s *Kindling) stopStreams(n int) (map[string]string, error) {
	dir := filepath.Join(s.ws.IssueDir(n), "reports")
	streams, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	modified := map[string]time.Time{}
	for _, path := range streams {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		modified[path] = info.ModTime()
	}
	slices.SortFunc(streams, func(a, b string) int {
		return cmp.Or(modified[b].Compare(modified[a]), strings.Compare(a, b))
	})

	files := map[string]string{}
	for _, stream := range streams[:min(len(streams), diagnosisStreams)] {
		for _, path := range []string{stream, strings.TrimSuffix(stream, ".jsonl") + ".stderr"} {
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if over := len(data) - diagnosisStreamCap; over > 0 {
				data = data[over:]
				// Start at a whole line, so each line of a stream still parses.
				if i := bytes.IndexByte(data, '\n'); i >= 0 {
					data = data[i+1:]
				}
			}
			if len(data) > 0 {
				files[filepath.Base(path)] = string(data)
			}
		}
	}
	return files, nil
}

func (s *Kindling) diagnosisBrief(ctx context.Context, o observed, st Statement, files map[string]string) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	built, err := s.syncBuild(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	if err := s.writeLinkedWork(ctx, &b, o.issue.Number); err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "\n# Task\n\nKindling is about to ask the maintainer to unblock issue #%d. Find the cause and decide what follows. /work holds the default branch, read-only.\n\n## What the maintainer would be told\n\n**%s.** %s\n\n%s\n\n%s\n",
		o.issue.Number, neutralise(st.Summary), neutralise(st.Blocks), neutralise(st.Why), neutralise(st.Do))
	s.writeStop(&b, o)

	b.WriteString("\n## The running kindling\n\n")
	if built == "" {
		b.WriteString("Its build cannot be identified, so it may lack fixes that /work has.\n")
	} else {
		fmt.Fprintf(&b, "It was built from %s. /work may hold fixes it lacks.\n", built)
	}
	if steps := s.config().Self.Rebuild; len(steps) > 0 {
		fmt.Fprintf(&b, "The maintainer rebuilds it with:\n%s\n", indentedRebuild(strings.Join(steps, "\n")))
	}
	b.WriteString("\n## Attempt streams\n\n")
	if len(files) == 0 {
		b.WriteString("None are kept.\n")
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&b, "- /launch/%s\n", name)
	}
	if err := s.writeOpenIssues(ctx, &b, o.issue.Number); err != nil {
		return "", err
	}
	return b.String(), nil
}
