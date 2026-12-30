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

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	shared "github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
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
}`, "STATEMENT_CATEGORIES", `"", "`+strings.Join(issue.StatementCategories, `", "`)+`"`))

const (
	diagnosisStreams   = 4
	diagnosisStreamCap = 256 << 10
)

// diagnosable reports whether a stop for cause is diagnosed before it becomes
// Action needed. An issue gets one diagnosis between releases and the chain of
// issues filed to unblock one another is bounded as triage's is, so a wrong
// diagnosis still reaches the maintainer.
func (s *Kindling) diagnosable(o observed, cause string) bool {
	if o.Ledger.CeilingTriage() != nil || o.Ledger.CeilingRemainder() != nil {
		return false
	}
	if _, ok := s.config().Roles[config.RoleDiagnoser]; !ok {
		return false
	}
	if d, _ := o.Ledger.LastDiagnosis(); d != nil && d.Purpose == issue.PurposeCeilingDiagnosis {
		return false
	}
	switch cause {
	case issue.CauseHarness:
		if o.Spend.Outcome == issues.AtCeiling {
			return false
		}
	}
	// No model overrules an attempt's maintainer need or another cause that
	// has its own path.
	if ownsPath(cause) {
		return false
	}
	// A deferral would abandon a closure that is part way through.
	if closure, _ := o.PendingClosure(); closure != nil {
		return false
	}
	return o.Issue.State == "open" && o.Generation < maxTriageGeneration &&
		o.Ledger.RunsSinceRelease(config.RoleDiagnoser) == 0
}

func diagnosed(o observed) action {
	last := o.Ledger.Last()
	t := last.Triage
	if t.Action != issue.TriageMaintainer {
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
	diagnosisBrief(ctx context.Context, o issue.Snapshot, st issue.Statement, files map[string]string) (string, error)
}

// diagnoseOrder is the stop the loop would otherwise raise.
type diagnoseOrder struct {
	stop    issue.Statement
	ceiling *issue.CeilingDiagnosis // set when the stop is the spend ceiling
}

func (j *diagnoseJob) with(o diagnoseOrder) jobs.Job { return &diagnoseWork{j, o} }

type diagnoseWork struct {
	*diagnoseJob
	diagnoseOrder
}

func (j diagnoseWork) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	rec := issue.Attempt{Role: config.RoleDiagnoser, Started: time.Now(), Statement: &j.stop}
	if j.ceiling != nil {
		rec.Purpose, rec.CeilingDiagnosis = issue.PurposeCeilingDiagnosis, j.ceiling
	}
	// The attempt that stopped may have met a broken harness, so prefer the other.
	var stopped *string
	for _, a := range o.Ledger.Attempts {
		if a.Profile != "" {
			stopped = &a.Profile
		}
	}
	profile, err := shared.SelectIndependent(j.cfg().Roles[config.RoleDiagnoser].Profiles, stopped, "", j.family)
	if err != nil {
		if j.ceiling == nil {
			return nil, err
		}
		rec.Outcome, rec.Detail = issue.OutcomeFailed, err.Error()
		return issue.Completed{rec}, nil
	}
	rec.Profile = profile

	t, err := j.decide(ctx, c, o, &rec)
	switch {
	case jobs.Stopping(ctx, err):
		return nil, err
	case err != nil:
		rec.Outcome, rec.Detail = issue.OutcomeFailed, err.Error()
	case t != nil:
		rec.Outcome, rec.Detail, rec.Triage = issue.OutcomeDone, t.Action+": "+t.Reason, t
	}
	return issue.Completed{rec}, nil
}

// decide returns the decision, or nil with the outcome recorded on rec when
// the attempt ended without a result.
func (j diagnoseWork) decide(ctx context.Context, c jobs.Context, o issue.Snapshot, rec *issue.Attempt) (*issue.Triage, error) {
	files, err := j.facts.stopStreams(o.Issue.Number)
	if err != nil {
		return nil, err
	}
	work, err := c.Open(ctx, j.base())
	if err != nil {
		return nil, err
	}
	turn := jobs.Turn{Files: files}
	if turn.Text, err = j.facts.diagnosisBrief(ctx, o, j.stop, files); err != nil {
		return nil, err
	}
	if j.ceiling != nil {
		turn.Text += ceilingDiagnosisBrief(o, *j.ceiling)
		if turn.Schema, err = ceilingDiagnoserSchema(); err != nil {
			return nil, err
		}
	}

	var reply jobs.Reply
	err = c.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		reply, err = slot.Ask(ctx, work, rec, turn)
		return err
	})
	if err != nil {
		return nil, err
	}
	if reply.Outcome != "" {
		rec.Outcome, rec.Detail = reply.Outcome, reply.Detail
		return nil, nil
	}
	var t issue.Triage
	if err := json.Unmarshal(reply.Result, &t); err != nil {
		return nil, fmt.Errorf("result does not match the schema: %w", err)
	}
	if rec.CeilingDiagnosis != nil {
		if err := readDiagnosisResult(rec.CeilingDiagnosis, o, t, reply.Result); err != nil {
			return nil, err
		}
		return &t, nil
	}
	if !slices.Contains([]string{issue.TriageRetry, issue.TriageExisting, issue.TriageTask, issue.TriageDesign, issue.TriageMaintainer}, t.Action) {
		return nil, fmt.Errorf("the diagnosis returned the unknown action %q", t.Action)
	}
	return &t, nil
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

func (s *Kindling) diagnosisBrief(ctx context.Context, o issue.Snapshot, st issue.Statement, files map[string]string) (string, error) {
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
	if err := s.writeLinkedWork(ctx, &b, o.Issue.Number); err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "\n# Task\n\nKindling is about to ask the maintainer to unblock issue #%d. Find the cause and decide what follows. /work holds the default branch, read-only.\n\n## What the maintainer would be told\n\n**%s.** %s\n\n%s\n\n%s\n",
		o.Issue.Number, issue.Neutralise(st.Summary), issue.Neutralise(st.Blocks), issue.Neutralise(st.Why), issue.Neutralise(st.Do))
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
	if err := s.writeOpenIssues(ctx, &b, o.Issue.Number); err != nil {
		return "", err
	}
	return b.String(), nil
}
