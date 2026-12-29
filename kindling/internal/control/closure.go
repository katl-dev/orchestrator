package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/tracker"
)

const (
	closureClose  = "close"
	closureStands = "stands"
	closureUnsure = "unsure"
)

var closureSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object", "additionalProperties": false,
  "required": ["verdict", "reason", "account", "replacements", "drafts"],
  "properties": {
    "verdict": {"type": "string", "enum": ["close", "stands", "unsure"]},
    "reason": {"type": "string"},
    "account": {"type": "array", "items": {
      "type": "object", "additionalProperties": false,
      "required": ["quote", "disposition", "evidence", "issue", "draft"],
      "properties": {
        "quote": {"type": "string"},
        "disposition": {"type": "string", "enum": ["met", "dropped", "moved", "draft"]},
        "evidence": {"type": "string"},
        "issue": {"type": "integer"},
        "draft": {"type": "string"}
      }
    }},
    "replacements": {"type": "array", "items": {
      "type": "object", "additionalProperties": false,
      "required": ["issue", "revision", "body"],
      "properties": {
        "issue": {"type": "integer"},
        "revision": {"type": "string"},
        "body": {"type": "string"}
      }
    }},
    "drafts": {"type": "array", "items": DRAFT_ITEM}
  }
}`, "DRAFT_ITEM", draftItem(`"task", "design", "spike", "epic"`)))

type closureResult struct {
	Verdict      string                   `json:"verdict"`
	Reason       string                   `json:"reason"`
	Account      []requirementDisposition `json:"account"`
	Replacements []closureReplacement     `json:"replacements"`
	Drafts       draftSet                 `json:"drafts"`
}

type requirementDisposition struct {
	Quote       string `json:"quote"`
	Disposition string `json:"disposition,omitempty"`
	Evidence    string `json:"evidence"`
	Issue       int    `json:"issue"`
	Draft       string `json:"draft"`
}

type closureReplacement struct {
	Issue    int    `json:"issue"`
	Revision string `json:"revision"`
	Body     string `json:"body"`
}

func closureDraftKey(started time.Time, key string) string {
	return (origin{Started: started}).key() + "-closure-" + key
}

func closureScope(i github.Issue) string {
	return tracker.BodyRevision(fmt.Sprintf("%d\n%d\n%s\n%s", i.Parent, i.SubIssues.Total, i.Title, stripMarkers(i.Body)))
}

// pendingClosure reads the active decision and its assessment, if any.
// A released hold can resume a transfer only when its original ledger
// entries still exist. The body marker contributes scheduling, not authority.
func (o observed) pendingClosure() (decision, assessment *Attempt) {
	attempts := slices.DeleteFunc(slices.Clone(o.ledger.Attempts), func(a Attempt) bool { return a.Purpose == purposeEpicSplit })
	end := len(attempts)
	for end >= 3 && attempts[end-1].Outcome == outcomeReleased && attempts[end-2].Outcome == outcomeEscalated {
		end -= 2
	}
	if end > 0 && end < len(attempts) && attempts[end-1].Outcome == closureClose {
		attempts = attempts[:end]
	}
	// An operator stop is not an assessment, so the closure is assessed again.
	for len(attempts) > 0 && stoppedAssessment(attempts[len(attempts)-1]) && attempts[len(attempts)-1].Purpose != purposeCeilingClosure {
		attempts = attempts[:len(attempts)-1]
	}
	if len(attempts) == 0 {
		return nil, nil
	}
	last := &attempts[len(attempts)-1]
	if !last.ClosureFor.IsZero() && len(attempts) >= 2 {
		assessment = last
		last = &attempts[len(attempts)-2]
		if !last.Started.Equal(assessment.ClosureFor) {
			return nil, nil
		}
	}
	if last.Role != config.RoleTriager || last.Final || last.Triage == nil || last.Triage.Action != triageClose || last.Outcome != outcomeDone {
		return nil, nil
	}
	return last, assessment
}

func stoppedAssessment(a Attempt) bool {
	return !a.ClosureFor.IsZero() && a.Outcome == outcomeStopped
}

func (s *Kindling) assessClosure(ctx context.Context, j *job, o observed) error {
	n := o.issue.Number
	decision, _ := o.pendingClosure()
	refuse := func(problem string) error {
		if decision.Purpose == purposeCeilingTriage || o.spend.outcome == issues.AtCeiling {
			return s.handOver(ctx, o, *ceilingHold(o, problem).statement)
		}
		return s.handOver(ctx, o, fixedStatement(causeTriage, problem))
	}
	t, target := decision.Triage, decision.TriageTarget
	if target == nil || closureScope(o.issue) != target.SourceScope {
		return refuse("The source issue scope changed after triage.")
	}
	if strings.TrimSpace(t.Reason) == "" || strings.TrimSpace(t.Evidence) == "" ||
		t.PRDisposition != "" || t.ReplacementBody != "" {
		return refuse("Closing an issue requires a reason and evidence without a replacement body or PR disposition.")
	}
	work, err := s.jobCheckout(ctx, j, s.defaultRef())
	if err != nil {
		return err
	}
	env, _, err := s.loadEnv(ctx, j, work, false)
	if err != nil {
		return err
	}
	issue, err := s.issueText(ctx, o)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString(issue)
	if err := s.writeLinkedWork(ctx, &b, n); err != nil {
		return err
	}
	fmt.Fprintf(&b, "\n# Task\n\nAssess the proposed closure in closure mode. /work holds the default branch, read-only.\n\n## Triage finding\n\n%s\n\n%s\n", t.Reason, t.Evidence)
	if target.PR > 0 {
		fmt.Fprintf(&b, "\nTriage saw the issue's open PR #%d at %s.\n", target.PR, target.Head)
	}

	role := config.RoleDesigner
	profile := escalate(o.ledger, role, s.config().Roles[role].Profiles, 0)
	attempt := Attempt{
		Role: role, Profile: profile, Started: time.Now(), EnvID: env.ID, ClosureFor: decision.Started,
	}
	atCeiling := decision.Purpose == purposeCeilingTriage || o.spend.outcome == issues.AtCeiling
	allowFiling := triageable(o, s.config().Limits)
	if decision.Purpose == purposeCeilingTriage {
		allowFiling = target.AllowFiling
	}
	if atCeiling {
		attempt.Purpose = purposeCeilingClosure
		attempt.TriageTarget = &triageTarget{AllowFiling: allowFiling}
		if !allowFiling {
			b.WriteString("\nThe filing allowance is exhausted. Return no new drafts.\n")
		}
	}
	run, err := s.runAgent(ctx, j, &attempt, env, work, agentTurn{text: b.String()}, nil, nil, closureSchema)
	if err != nil && stopping(ctx, err) {
		return err
	}
	attempt.Outcome, attempt.Detail = run.outcome, run.detail
	var result closureResult
	switch {
	case err != nil:
		attempt.Outcome, attempt.Detail = outcomeFailed, err.Error()
	case run.outcome == "":
		if err := json.Unmarshal(run.result, &result); err != nil {
			attempt.Outcome, attempt.Detail = outcomeFailed, "The closure assessment could not be read."
		} else if atCeiling && !allowFiling && len(result.Drafts) > 0 {
			attempt.Outcome, attempt.Detail = outcomeFailed, "The ceiling closure cannot file drafts at the filing bound."
		} else if err := result.validate(o.issue); err != nil {
			attempt.Outcome, attempt.Detail = outcomeFailed, err.Error()
		} else {
			attempt.Outcome, attempt.Detail = result.Verdict, result.Reason
		}
	}

	attempt.Detail = oneLine(attempt.Detail, 800)
	if attempt.Outcome == outcomeFailed {
		result = closureResult{}
	}
	key := keyMarker(kindClosure, timeKey(decision.Started))
	body := "**Closure assessment.**\n\n" + neutralise(attempt.Detail)
	// Save the account and its ledger entry together. Reconcile publishes
	// pending displays by key before acting on the saved assessment.
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		if slices.ContainsFunc(d.Ledger.Attempts, func(prior Attempt) bool {
			return prior.ClosureFor.Equal(decision.Started) && !stoppedAssessment(prior)
		}) {
			return
		}
		d.removeRunning(attempt.Started)
		addRecord(&d.ClosureAssessments, result, n, key, body)
		d.Ledger.Attempts = append(d.Ledger.Attempts, attempt)
		d.showLedger(n)
	})
}

func (r closureResult) validate(source github.Issue) error {
	if strings.TrimSpace(r.Reason) == "" {
		return refusal("The closure assessment has no reason.")
	}
	switch r.Verdict {
	case closureStands, closureUnsure:
		if len(r.Account)+len(r.Replacements)+len(r.Drafts) != 0 {
			return refusal("An assessment that does not recommend closure must leave the account, replacements and drafts empty.")
		}
		return nil
	case closureClose:
	default:
		return refusal("The closure assessment has no supported verdict.")
	}
	if len(r.Account) == 0 {
		return refusal("The closure assessment does not account for any source requirements.")
	}
	coveredIssues, coveredDrafts := map[int]bool{}, map[string]bool{}
	quotes := map[string]bool{}
	visible := stripMarkers(source.Body)
	for _, row := range r.Account {
		quote := strings.TrimSpace(row.Quote)
		if quote == "" || quotes[quote] || !strings.Contains(visible, quote) {
			return refusal("The closure account must quote distinct requirements from the source body.")
		}
		quotes[quote] = true
		switch {
		case (row.Disposition == "met" || row.Disposition == "dropped") &&
			strings.TrimSpace(row.Evidence) != "" && row.Issue == 0 && row.Draft == "":
		case row.Disposition == "moved" && row.Issue > 0 && row.Issue != source.Number && row.Draft == "":
			coveredIssues[row.Issue] = true
		case row.Disposition == "draft" && row.Issue == 0 && row.Draft != "":
			coveredDrafts[row.Draft] = true
		default:
			return refusal("Unsupported or uncovered requirement: " + oneLine(quote, 200))
		}
	}
	for _, move := range r.Replacements {
		if !coveredIssues[move.Issue] || strings.TrimSpace(move.Revision) == "" ||
			replacementScope(move.Body) == "" || !hasDoneWhen(move.Body) {
			return refusal(fmt.Sprintf("Destination #%d needs one integrated body with a Done when and a body revision.", move.Issue))
		}
		delete(coveredIssues, move.Issue)
	}
	for _, d := range r.Drafts {
		what, _, ok := issues.SectionWithPrefix(d.Body, doneWhenName)
		if !coveredDrafts[d.Key] || strings.TrimSpace(what) == "" || !ok {
			return refusal(fmt.Sprintf("Draft %q needs its own scope and Done when and must carry an accounted requirement.", d.Key))
		}
		delete(coveredDrafts, d.Key)
	}
	if len(coveredIssues)+len(coveredDrafts) != 0 {
		return refusal("The closure account names a destination without a replacement body or draft.")
	}
	return nil
}

func (s *Kindling) applyClosure(ctx context.Context, o observed) error {
	decision, assessment := o.pendingClosure()
	var rejected refusal
	err := s.transferClosure(ctx, o, decision, assessment)
	if errors.As(err, &rejected) {
		doc, err := s.store.load(o.issue.Number)
		if err != nil {
			return err
		}
		if p := doc.EpicSplit; p != nil && p.Source == o.issue.Number && p.Refusals >= 2 {
			return s.appendAttempt(ctx, nil, o.issue.Number, Attempt{
				Role: roleKindling, Outcome: outcomeFilingRefused, Started: time.Now(), Detail: rejected.Error(),
			})
		}
		if assessment.Purpose == purposeCeilingClosure || decision.Purpose == purposeCeilingTriage {
			return s.handOver(ctx, o, *ceilingHold(o, rejected.Error()).statement)
		}
		return s.handOver(ctx, o, fixedStatement(causeTriage, rejected.Error()))
	}
	return err
}

func (s *Kindling) transferClosure(ctx context.Context, o observed, decision, assessment *Attempt) error {
	if assessment.Outcome != closureClose {
		return refusal("The designer could not establish that the issue should close. " + assessment.Detail)
	}
	target, n := decision.TriageTarget, o.issue.Number
	if target == nil || closureScope(o.issue) != target.SourceScope {
		return refusal("The source issue scope changed after triage.")
	}
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	key := keyMarker(kindClosure, timeKey(decision.Started))
	k := slices.IndexFunc(doc.ClosureAssessments, func(rec displayRecord[closureResult]) bool {
		return rec.Display.Marker == key
	})
	if k < 0 || doc.ClosureAssessments[k].Value.Verdict != closureClose {
		return refusal("The recorded closure account is missing or does not match the ledger.")
	}
	r := doc.ClosureAssessments[k].Value
	if assessment.Purpose == purposeCeilingClosure && (assessment.TriageTarget == nil || !assessment.TriageTarget.AllowFiling) && len(r.Drafts) > 0 {
		return refusal("The ceiling closure cannot file drafts at the filing bound.")
	}
	if err := r.validate(o.issue); err != nil {
		return err
	}
	if _, err := s.checkTriagePR(ctx, n, o.pr, o.branchHead, target, true); err != nil {
		return err
	}
	destinations, err := s.closureDestinations(ctx, r.Replacements)
	if err != nil {
		return err
	}
	deps, err := s.readDirectDependencies(ctx, n)
	if err != nil {
		return err
	}

	// Keep the source scheduled if a later pass must finish after the PR
	// closes. The marker contributes no authority and does not change scope.
	marker, err := encodeMarker(kindClosingPending, decision.Started)
	if err != nil {
		return err
	}
	prepare := func() error {
		if target.PR != 0 && !strings.Contains(o.issue.Body, marker) {
			marked := o.issue.Body + "\n\n" + marker
			if len(marked) > maxCommentBody {
				return refusal("There is no room in the source issue for the pending closure marker.")
			}
			if err := s.replaceIssueBody(ctx, o.issue, marked); err != nil {
				return err
			}
		}
		for k, move := range r.Replacements {
			i := destinations[k]
			if err := s.replaceIssueBody(ctx, i, replacementBody(i, move.Body)); err != nil {
				return err
			}
		}
		return nil
	}
	drafts := slices.Clone(r.Drafts)
	for k := range drafts {
		drafts[k].Distinct = true
		drafts[k].Generation = o.generation + 1
		drafts[k].OriginKey = closureDraftKey(decision.Started, drafts[k].Key)
	}
	var verified []github.Issue
	verify := func(filed []standing) error {
		for _, f := range filed {
			destinations = append(destinations, f.Issue)
		}
		if err := s.transferClosureLinks(ctx, deps, destinations); err != nil {
			return err
		}
		if target.PR != 0 {
			explanation := fmt.Sprintf("**Closed as obsolete.**\n\n%s\n\nSee the closure assessment on issue #%d.", neutralise(assessment.Detail), n)
			if err := s.disposeTriagePR(ctx, n, decision, explanation); err != nil {
				return err
			}
		}

		// Recheck the bodies, filed destinations and live waits after PR
		// disposal. Transfers stay visible if a changed endpoint needs repair.
		verified, err = s.closureDestinations(ctx, r.Replacements)
		if err != nil {
			return err
		}
		for k, move := range r.Replacements {
			if i := verified[k]; i.Body != replacementBody(i, move.Body) {
				return refusal(fmt.Sprintf("The replacement for #%d is no longer visible.", i.Number))
			}
		}
		for _, f := range filed {
			i, problem, err := s.openIssueByNumber(ctx, f.Issue.Number)
			if err != nil {
				return err
			}
			if problem != "" || i.ID != f.Issue.ID {
				return refusal(fmt.Sprintf("The filed destination #%d is no longer open.", f.Issue.Number))
			}
			verified = append(verified, i)
		}
		deps, err = s.readDirectDependencies(ctx, n)
		if err != nil {
			return err
		}
		if err := s.transferClosureLinks(ctx, deps, verified); err != nil {
			return err
		}

		return nil
	}
	filed, err := s.fileDrafts(ctx, n, n, fmt.Sprintf("_Opened by kindling to carry work from #%d._", n), drafts, filingHooks{
		before: prepare, verify: verify, destinations: destinations,
	})
	if err != nil {
		return err
	}

	return s.finishClosure(ctx, n, decision, r, verified, filed)
}

func (s *Kindling) closureDestinations(ctx context.Context, moves []closureReplacement) ([]github.Issue, error) {
	var destinations []github.Issue
	for _, move := range moves {
		i, problem, err := s.openIssueByNumber(ctx, move.Issue)
		if err != nil {
			return nil, err
		}
		if problem != "" {
			return nil, refusal(problem)
		}
		i.Parent = s.gh.ParentOf(i)
		visible, admitted := s.render(i.User.Login, i.Body)
		if !admitted {
			return nil, refusal(fmt.Sprintf("The body of #%d is withheld, so its requirements cannot be preserved.", i.Number))
		}
		body := replacementBody(i, move.Body)
		if len(body) > maxCommentBody {
			return nil, refusal(fmt.Sprintf("The replacement for #%d exceeds GitHub's body limit.", i.Number))
		}
		if i.Body != body && tracker.BodyRevision(visible) != move.Revision {
			return nil, refusal(fmt.Sprintf("The body of #%d changed after the designer read it. Its edit has been preserved.", i.Number))
		}
		destinations = append(destinations, i)
	}
	return destinations, nil
}

func (s *Kindling) replaceIssueBody(ctx context.Context, i github.Issue, body string) error {
	err := s.gh.SetIssueBody(ctx, i.Number, body, i.Body)
	if errors.Is(err, github.ErrIssueBodyChanged) {
		return refusal(fmt.Sprintf("Issue #%d changed before Kindling could rewrite its body.", i.Number))
	}
	return err
}

type directDependencies struct {
	blockers, dependants []github.Issue
}

func (s *Kindling) readDirectDependencies(ctx context.Context, n int) (directDependencies, error) {
	var deps directDependencies
	var err error
	if deps.blockers, err = s.gh.BlockedBy(ctx, n); err != nil {
		return deps, err
	}
	deps.dependants, err = s.gh.Blocking(ctx, n)
	return deps, err
}

func (s *Kindling) transferClosureLinks(ctx context.Context, deps directDependencies, destinations []github.Issue) error {
	var links []link
	for _, d := range destinations {
		for _, b := range deps.blockers {
			links = append(links, link{d, b})
		}
		for _, w := range deps.dependants {
			links = append(links, link{w, d})
		}
	}
	for _, l := range links {
		if l.waiting.State != "open" || l.blocker.State != "open" || l.waiting.ID == l.blocker.ID {
			continue
		}
		for _, i := range []github.Issue{l.waiting, l.blocker} {
			if !strings.EqualFold(s.gh.RepositoryOf(i), s.gh.Repo) {
				return refusal(fmt.Sprintf("Cannot safely transfer an edge involving %s#%d.", s.gh.RepositoryOf(i), i.Number))
			}
		}
	}
	return s.applyLinks(ctx, links)
}

func (s *Kindling) finishClosure(ctx context.Context, n int, decision *Attempt, r closureResult, destinations []github.Issue, filed []standing) error {
	target := decision.TriageTarget
	var moved []int
	for _, i := range destinations {
		moved = append(moved, i.Number)
	}
	slices.Sort(moved)
	closing := Closing{Moved: slices.Compact(moved)}
	var b strings.Builder
	b.WriteString("**Closing as not planned.**\n\n" + neutralise(r.Reason))
	if target.PR != 0 {
		fmt.Fprintf(&b, "\n\nClosed PR #%d without merging. Its work remains available through the pull-request ref.", target.PR)
	}
	draftNumbers := map[string]int{}
	for k, d := range r.Drafts {
		draftNumbers[d.Key] = filed[k].Issue.Number
	}
	for _, row := range r.Account {
		fmt.Fprintf(&b, "\n\n- %s — %s", oneLine(neutralise(row.Quote), maxCommentBody), row.Disposition)
		if row.Issue > 0 {
			fmt.Fprintf(&b, " into #%d", row.Issue)
		}
		if row.Draft != "" {
			fmt.Fprintf(&b, " filed as #%d", draftNumbers[row.Draft])
		}
		if row.Evidence != "" {
			fmt.Fprintf(&b, ". %s", neutralise(row.Evidence))
		}
	}
	if open, err := s.closureSourceOpen(ctx, n, target); err != nil || !open {
		return err
	}

	// The keyed comment and a fresh issue read settle a replay. The close
	// request is the last write after the account and its transfers are visible.
	if err := s.publishClosing(ctx, n, b.String(), &closing, &completion{Decision: decision.Started}); err != nil {
		return err
	}
	if open, err := s.closureSourceOpen(ctx, n, target); err != nil || !open {
		return err
	}
	if err := s.gh.CloseObsoleteIssue(ctx, n); err != nil {
		return err
	}
	current, err := s.gh.Issue(ctx, n)
	if err != nil {
		return err
	}
	if current.State != "closed" || current.StateReason != "not_planned" {
		return fmt.Errorf("issue #%d is not yet closed as not planned", n)
	}
	return s.store.settleCompletion(n, true, nil)
}

func (s *Kindling) closureSourceOpen(ctx context.Context, n int, target *triageTarget) (bool, error) {
	i, err := s.gh.Issue(ctx, n)
	if err != nil || i.State != "open" {
		return false, err
	}
	pr, err := s.gh.PRForBranch(ctx, branchName(n))
	if err != nil || held(i, pr) {
		return false, err
	}
	i.Parent = s.gh.ParentOf(i)
	if closureScope(i) != target.SourceScope {
		return false, refusal("The source issue scope changed during the transfer.")
	}
	return true, nil
}
