package control

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// origin marks an issue triage opened: the issue it unblocks and the triage
// that asked for it, which together detect a repeat.
type origin struct {
	For     int       `json:"for"`
	Started time.Time `json:"started"`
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
		} else if problem := validateTriage(o, t); problem != "" {
			rec.Outcome, rec.Detail = outcomeFailed, problem
		} else {
			if t.replans() {
				target := &replanTarget{BodyHash: issueBodyHash(o.issue.Body)}
				for _, m := range markerRE.FindAllStringSubmatch(o.issue.Body, -1) {
					if m[1] == kindOrigin {
						target.OriginMarkers = append(target.OriginMarkers, m[0])
					}
				}
				if o.pr != nil {
					target.PR, target.Head = o.pr.Number, o.pr.Head.SHA
				}
				if t.Action == triageChangePlan {
					target.Predecessor = o.plan.Started
				}
				rec.ReplanTarget = target
			}
			rec.Outcome, rec.Detail, rec.Triage = outcomeTriaged, t.Action+": "+t.Reason, &t
		}
	}
	return s.appendAttempt(ctx, n, rec)
}

func issueBodyHash(body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
}

func validateTriage(o observed, t Triage) string {
	if strings.TrimSpace(t.Reason) == "" {
		return "Triage must give a reason."
	}
	switch t.Action {
	case triageChangePlan, triageRedoPlan, triageSplit:
		if o.design() || t.Issue != 0 || strings.TrimSpace(t.RevisedBody) == "" {
			return "Replanning requires an implementer issue, a replacement body and issue set to zero."
		}
		if t.Action == triageChangePlan {
			if !o.planInForce() || strings.TrimSpace(t.Guidance) == "" {
				return "Changing a plan requires an active plan and revision guidance."
			}
		} else if t.Guidance != "" {
			return "Only change_plan takes guidance."
		}
		switch {
		case o.pr == nil && t.PRDisposition != "":
			return "There is no open pull request to keep or close."
		case o.pr != nil && t.PRDisposition != dispositionKeep && t.PRDisposition != dispositionClose:
			return "Choose keep or close for the open pull request."
		}
	case triageRetry, triageExisting, triageTask, triageDesign, triageMaintainer:
		if t.Guidance != "" || t.RevisedBody != "" || t.PRDisposition != "" {
			return "Only a replan takes guidance, a replacement body or a pull request disposition."
		}
	default:
		return "Triage returned an unknown action."
	}
	if t.Action == triageTask || t.Action == triageDesign || t.Action == triageSplit {
		if strings.TrimSpace(t.Title) == "" || strings.TrimSpace(t.Body) == "" {
			return "Triage must give the new issue a title and body."
		}
	} else if t.Title != "" || t.Body != "" {
		return "Title and body are only for a new issue."
	}
	if (t.Action == triageExisting && t.Issue <= 0) || (t.Action != triageExisting && t.Issue != 0) {
		return "Only existing takes an issue number, and it must name an issue."
	}
	return ""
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
	if !o.design() {
		b.WriteString("\nFor this implementer issue you may change the approach or divide the existing requirements into ordered issues. A change to the requirements themselves is for the maintainer.\n")
	}
	if o.planInForce() {
		writePlan(&b, o.plan)
	}
	if o.review != nil {
		b.WriteString("\n## Latest review in this planning cycle\n")
		writeReview(&b, o.review)
	}
	if o.pr != nil {
		fmt.Fprintf(&b, "\nOpen pull request #%d at head %s.\n", o.pr.Number, o.pr.Head.SHA)
	} else {
		b.WriteString("\nThere is no open pull request.\n")
	}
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
	if pending := o.ledger.pendingReplan(); pending != nil {
		return s.applyReplan(ctx, o, *pending)
	}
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
		b, err := s.ensureBlockerIssue(ctx, origin{For: n, Started: last.Started}, t, true)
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

// existingBlocker returns the open issue triage named, or why it cannot block
// issue n.
func (s *Kindling) existingBlocker(ctx context.Context, n, blocker int) (github.Issue, string, error) {
	if blocker == n || blocker <= 0 {
		return github.Issue{}, fmt.Sprintf("Triage named issue %d as the blocker, which cannot block this one.", blocker), nil
	}
	i, err := s.gh.Issue(ctx, blocker)
	if err != nil {
		return i, "", err
	}
	if i.State != "open" || i.PullRequest != nil {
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

// ensureBlockerIssue uses the exact origin across all states so a blocker
// closed before recovery is still the issue this decision filed.
func (s *Kindling) ensureBlockerIssue(ctx context.Context, from origin, t Triage, create bool) (github.Issue, error) {
	marker, err := encodeMarker(kindOrigin, from)
	if err != nil {
		return github.Issue{}, err
	}
	issues, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		return github.Issue{}, err
	}
	for _, i := range issues {
		if i.PullRequest == nil && i.User.Login == s.self && strings.Contains(i.Body, marker) {
			return i, nil
		}
	}
	if !create {
		return github.Issue{}, nil
	}
	labels := s.cfg.Issues.Labels
	if t.Action == triageDesign {
		labels = []string{s.cfg.Issues.DesignLabel}
	}
	body := fmt.Sprintf("%s\n\n_Opened by kindling to unblock #%d._\n\n%s\n", neutralise(t.Body), from.For, marker)
	return s.gh.CreateIssue(ctx, neutralise(oneLine(t.Title, 200)), body, labels)
}
