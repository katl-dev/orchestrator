package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
)

// rewriteTriageBody stages or resumes the body effect of a checked change or
// redo. The action caller owns validation and completion of the whole decision.
func (r reconciler) rewriteTriageBody(ctx context.Context, row *controlplane.Resource, item itemRecord, d *triageDecision, readyLabel string) (bool, error) {
	if d.Input == nil || d.Input.RewriteRevision == "" || d.Input.Plan != latestPlan(item.Plans).Generation {
		return false, triageRefusal("The source revision or plan shown to triage is no longer provable.")
	}
	var choice struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(d.Result, &choice); err != nil {
		return false, err
	}
	if choice.Action != "change" && choice.Action != "redo" || strings.TrimSpace(d.Replacement) == "" {
		return false, triageRefusal("The recorded decision does not provide a change or redo replacement.")
	}
	source, err := r.readRewriteIssue(ctx, item.Issue)
	if err != nil {
		return false, err
	}
	rev, known := admission.RewriteRevision(source)
	if !known {
		return false, triageRefusal("The source issue's exact revisions cannot be established.")
	}
	app, err := r.repo.AppAccountID(ctx)
	if err != nil {
		return false, err
	}
	edit := item.issueRewrite(d.Generation)
	if edit != nil && (edit.Action != choice.Action || edit.Input.Key() != d.Input.RewriteRevision) {
		return false, triageRefusal("The saved rewrite does not match the recorded decision.")
	}
	if edit != nil && edit.Result != nil {
		if rev != edit.OutputRevision() {
			return false, triageRefusal("The source issue changed after the rewrite was verified.")
		}
		return true, nil
	}
	if edit != nil && rev != edit.Input {
		return r.verifyTriageRewrite(ctx, row, item, d, edit, source, app)
	}
	if rev.Key() != d.Input.RewriteRevision {
		return false, triageRefusal("The admitted source scope changed after triage.")
	}
	assessment, err := r.admitSource(ctx, source, readyLabel)
	if err != nil {
		return false, err
	}
	if !assessment.Admitted || !assessment.Authorship && assessment.Readiness.Event.ID == "" {
		return false, triageRefusal("The source issue's admission cannot be established for the rewrite.")
	}
	if edit == nil {
		output := strings.TrimSpace(field.Neutralise(d.Replacement))
		if origin, ok := filing.ReadLoopOrigin(source, app); ok {
			output += "\n\n" + origin.Marker()
		}
		if output == source.Body {
			return true, nil
		}
		item.IssueRewrites = append(item.IssueRewrites, admission.IssueRewrite{
			Decision:  d.Generation,
			Action:    choice.Action,
			Input:     rev,
			Readiness: assessment.Readiness,
			Output:    output,
		})
		// The next pass reads back the input and checks admission again before
		// doing the write, even if nothing in the current process was lost.
		return false, r.checkpointTriage(ctx, row, item, d, "rewrite-intent")
	}
	if edit.Readiness != assessment.Readiness {
		if !assessment.Authorship && edit.Readiness.Name != "" {
			return false, triageRefusal("The supporting readiness application changed before the rewrite.")
		}
		// The source is still at edit.Input and the application was just checked
		// against that input. A repeat finds the same application and can write.
		edit.Readiness = assessment.Readiness
		return false, r.checkpointTriage(ctx, row, item, d, "")
	}

	// A repeat observes the saved input or the immediate App edit before
	// issuing another PATCH. An unexpected revision is never overwritten.
	if err := r.editSource(ctx, item.Issue, edit.Output); err != nil {
		return false, err
	}
	source, err = r.readRewriteIssue(ctx, item.Issue)
	if err != nil {
		return false, err
	}
	if rev, known := admission.RewriteRevision(source); known && rev == edit.Input {
		return false, nil
	}
	return r.verifyTriageRewrite(ctx, row, item, d, edit, source, app)
}

func (r reconciler) readRewriteIssue(ctx context.Context, number int) (github.Issue, error) {
	issue, err := r.issues.RefreshIssue(ctx, number)
	if errors.Is(err, github.ErrNotFound) || err == nil && (issue.Number != number || issue.State != "OPEN") {
		return github.Issue{}, triageRefusal("The source issue is no longer open.")
	}
	if err != nil {
		return github.Issue{}, err
	}
	return issue, r.checkTriageEndpointHolds(ctx, issue, 0)
}

func (r reconciler) verifyTriageRewrite(ctx context.Context, row *controlplane.Resource, item itemRecord, d *triageDecision, edit *admission.IssueRewrite, source github.Issue, app int64) (bool, error) {
	observed, ok := edit.Observe(source, app)
	if !ok {
		return false, triageRefusal("The source issue does not carry the expected App edit.")
	}
	edit.Result = observed
	if err := r.checkpointTriage(ctx, row, item, d, "rewrite-verified"); err != nil {
		edit.Result = nil
		return false, err
	}
	r.issues.InvalidateIssue(item.Issue)
	return true, nil
}
