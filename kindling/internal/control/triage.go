package control

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// origin marks an issue kindling opened, and detects a repeat. For triage it is
// the issue unblocked and the triage that asked. For grooming it is the groom
// issue and the draft's one-based Index, with no Started.
type origin struct {
	For     int       `json:"for"`
	Started time.Time `json:"started"`
	Index   int       `json:"index,omitempty"`
}

// triageJob asks the triager what unblocks an issue and records its attempt,
// from which derive carries the decision out or hands the issue over.
func (s *Kindling) triageJob(ctx context.Context, o observed, act action) error {
	n := o.issue.Number
	profile := escalate(o.ledger, config.RoleTriager, s.cfg.Roles[config.RoleTriager].Profiles)
	started := time.Now()
	if err := s.ws.sync(ctx); err != nil {
		return err
	}
	work, err := s.ws.checkout(ctx, n, "origin/"+s.defaultBranch)
	if err != nil {
		return err
	}
	env, err := sandbox.LoadEnv(ctx, work)
	if err != nil {
		return err
	}
	brief, err := s.triageBrief(ctx, o, act.reason)
	if err != nil {
		return err
	}
	run, err := s.runAgent(ctx, n, config.RoleTriager, profile, env, work, brief, "", nil, nil)
	if err != nil {
		return err
	}

	rec := Attempt{
		Role: config.RoleTriager, Profile: profile, Session: run.session, Outcome: run.outcome, Detail: run.detail,
		EnvID: env.ID, Cost: run.cost, Started: started, SessionUsage: run.usage, OtherModels: run.other,
	}
	if run.outcome == "" {
		var t Triage
		if err := json.Unmarshal(run.result, &t); err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		} else {
			rec.Outcome, rec.Detail, rec.Triage = outcomeTriaged, t.Action+": "+t.Reason, &t
		}
	}
	return s.appendAttempt(ctx, n, rec)
}

func (s *Kindling) triageBrief(ctx context.Context, o observed, reason string) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	open, err := s.gh.OpenIssues(ctx, nil)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, "\n# Task\n\nKindling cannot proceed with issue #%d. Decide what unblocks it. /work holds the default branch, read-only.\n\n## Why it stopped\n\n%s\n", o.issue.Number, reason)
	b.WriteString("\n## Other open issues\n\n")
	for _, i := range open {
		if i.Number != o.issue.Number && slices.Contains(s.authors, i.User.Login) {
			fmt.Fprintf(&b, "- #%d: %s\n", i.Number, i.Title)
		}
	}
	return b.String(), nil
}

// unblock carries out the ledger's latest triage: it opens the issue asked
// for and records the dependency. Under the upgrade rule it also removes the
// retired label. A decision it cannot carry out is handed over. Every step looks for
// its own earlier effect first, and the deferred entry that ends the triage is
// written last, so a crash anywhere repeats it safely.
func (s *Kindling) unblock(ctx context.Context, o observed) error {
	n, last := o.issue.Number, o.ledger.last()
	t := *last.Triage
	refuse := func(problem string) error {
		return s.handOver(ctx, o, fixedStatement(causeTriage, strings.TrimSpace(t.Reason+"\n\n"+problem)))
	}

	var blocker *github.Issue
	switch t.Action {
	case triageRetry:
	case triageExisting:
		b, problem, err := s.existingBlocker(ctx, n, t.Issue)
		if err != nil {
			return err
		}
		if problem != "" {
			return refuse(problem)
		}
		blocker = &b
	case triageTask, triageDesign:
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" {
			return refuse("Triage asked for an issue without a title and a body.")
		}
		b, err := s.ensureBlockerIssue(ctx, origin{For: n, Started: last.Started}, t)
		if err != nil {
			return err
		}
		blocker = &b
	default:
		return refuse("Triage returned the unknown action " + t.Action + ".")
	}

	text := "**Unblocked: retrying.**\n\n" + neutralise(t.Reason)
	if blocker != nil {
		if !slices.Contains(o.blockedBy, blocker.Number) {
			if err := s.gh.AddBlockedBy(ctx, n, blocker.ID); err != nil {
				return err
			}
		}
		text = fmt.Sprintf("**Blocked by #%d.** Kindling continues when it closes.\n\n%s", blocker.Number, neutralise(t.Reason))
	}
	if err := s.stateBlocked(ctx, n, text); err != nil {
		return err
	}
	if o.issue.HasLabel(labelStuck) {
		if err := s.gh.RemoveLabel(ctx, n, labelStuck); err != nil {
			return err
		}
	}
	detail := t.Reason
	if blocker != nil {
		detail = fmt.Sprintf("blocked by #%d: %s", blocker.Number, t.Reason)
	}
	s.log.Info("unblocking", "issue", n, "action", t.Action, "reason", detail)
	if err := s.appendAttempt(ctx, n, Attempt{Role: "kindling", Outcome: outcomeDeferred, Detail: detail, Started: time.Now()}); err != nil {
		return err
	}
	// A new blocker is only worked on once a resync selects it.
	go s.resync(ctx)
	return nil
}

// openIssueByNumber returns issue n, or in problem why it is not an open issue
// of the repository. An error means that is unknown.
func (s *Kindling) openIssueByNumber(ctx context.Context, n int) (i github.Issue, problem string, err error) {
	if i, err = s.gh.Issue(ctx, n); github.IsNotFound(err) {
		return i, fmt.Sprintf("#%d does not exist.", n), nil
	} else if err != nil {
		return i, "", err
	}
	if i.State != "open" || i.PullRequest != nil {
		problem = fmt.Sprintf("#%d is not an open issue.", n)
	}
	return i, problem, nil
}

// existingBlocker returns the open issue triage named, or why it cannot block
// issue n.
func (s *Kindling) existingBlocker(ctx context.Context, n, blocker int) (github.Issue, string, error) {
	if blocker == n || blocker <= 0 {
		return github.Issue{}, fmt.Sprintf("Triage named issue %d as the blocker, which cannot block this one.", blocker), nil
	}
	i, problem, err := s.openIssueByNumber(ctx, blocker)
	if err != nil {
		return i, "", err
	}
	if problem != "" {
		return i, fmt.Sprintf("Triage named #%d as the blocker, which is not an open issue.", blocker), nil
	}
	back, err := s.openBlockers(ctx, blocker)
	if err != nil {
		return i, "", err
	}
	if slices.ContainsFunc(back, func(b github.Issue) bool { return b.Number == n }) {
		return i, fmt.Sprintf("Triage named #%d as the blocker, which this issue already blocks.", blocker), nil
	}
	return i, "", nil
}

// ensureBlockerIssue opens the issue a triage asked for, unless an open one
// already carries its origin.
func (s *Kindling) ensureBlockerIssue(ctx context.Context, from origin, t Triage) (github.Issue, error) {
	open, err := s.gh.OpenIssues(ctx, nil)
	if err != nil {
		return github.Issue{}, err
	}
	labels := s.cfg.Issues.Labels
	if t.Action == triageDesign {
		labels = []string{s.cfg.Issues.DesignLabel}
	}
	note := fmt.Sprintf("_Opened by kindling to unblock #%d._", from.For)
	return s.ensureOriginIssue(ctx, open, from, oneLine(t.Title, 200), t.Body, note, labels)
}

// ensureOriginIssue returns the issue among known that kindling opened with this
// origin, or opens it. A repeat is detected by the origin's exact marker in an
// issue kindling wrote, so known must hold every issue that could carry it.
// title and body are model text; note is kindling's own.
func (s *Kindling) ensureOriginIssue(ctx context.Context, known []github.Issue, from origin, title, body, note string, labels []string) (github.Issue, error) {
	marker, err := encodeMarker(kindOrigin, from)
	if err != nil {
		return github.Issue{}, err
	}
	for _, i := range known {
		if i.PullRequest == nil && i.User.Login == s.self && strings.Contains(i.Body, marker) {
			return i, nil
		}
	}
	text := fmt.Sprintf("%s\n\n%s\n\n%s\n", neutralise(body), note, marker)
	return s.gh.CreateIssue(ctx, neutralise(title), text, labels)
}

// originOf returns the origin of an issue kindling opened, or nil.
func (s *Kindling) originOf(i github.Issue) (*origin, error) {
	return findMarker[origin]([]github.Comment{{User: i.User, Body: i.Body}}, s.self, kindOrigin)
}
