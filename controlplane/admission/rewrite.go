package admission

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

// IssueRevision binds exact text to the independently observed title and body
// revisions. For creation the attribution has no event ID.
type IssueRevision struct {
	Title              string             `json:"title"`
	Body               string             `json:"body"`
	TitleEdit          github.Attribution `json:"title_revision"`
	BodyEdit           github.Attribution `json:"body_revision"`
	BodyEdits          int                `json:"body_edits"`
	PreviousBodyEditID string             `json:"previous_body_edit_id,omitempty"`
}

// RewriteRevision requires the stable revisions used to fence a body write.
// Ordinary admission also works with snapshots that lack this edit history.
func RewriteRevision(issue github.Issue) (IssueRevision, bool) {
	title := fieldRevision(issue, issue.TitleEdit)
	body := fieldRevision(issue, issue.BodyEdit)
	if title.At.IsZero() || body.At.IsZero() || title.Edited && title.ID == "" ||
		body.Edited && body.ID == "" || issue.BodyHistory == nil || body.Edited != (issue.BodyHistory.Count > 0) {
		return IssueRevision{}, false
	}
	return IssueRevision{
		Title:              issue.Title,
		Body:               issue.Body,
		TitleEdit:          title,
		BodyEdit:           body,
		BodyEdits:          issue.BodyHistory.Count,
		PreviousBodyEditID: issue.BodyHistory.PreviousID,
	}, true
}

func fieldRevision(issue github.Issue, edit github.Attribution) github.Attribution {
	actor, at := lastWriter(issue.Author, issue.CreatedAt, edit)
	return github.Attribution{ID: edit.ID, Actor: actor, At: at.UTC(), Edited: hasEdit(edit)}
}

// Key is the revision bound to a triage grant, without copying the issue text
// into the grant metadata.
func (rev IssueRevision) Key() string {
	data, _ := json.Marshal(rev)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// ReadinessApplication identifies the human application at the root of a
// recorded chain. Its authorisation is re-evaluated whenever it is used.
type ReadinessApplication struct {
	Name  string             `json:"name"`
	Event github.Attribution `json:"event"`
}

func readinessApplication(name string, event github.Attribution) ReadinessApplication {
	event.At = event.At.UTC()
	return ReadinessApplication{Name: name, Event: event}
}

// IssueRewriteHistory is the WorkItem's durable rewrite evidence.
type IssueRewriteHistory struct {
	IssueRewrites []IssueRewrite `json:"issue_rewrites,omitempty"`
}

// IssueRewrite describes a single body write. Result is absent until the
// exact output and its immediate App edit have been read back.
type IssueRewrite struct {
	Decision  int64                `json:"decision"`
	Action    string               `json:"action"`
	Input     IssueRevision        `json:"input"`
	Readiness ReadinessApplication `json:"readiness,omitzero"`
	Output    string               `json:"output"`
	Result    *github.Attribution  `json:"result,omitempty"`
}

func (e IssueRewrite) validResult(edit github.Attribution, app int64) bool {
	return e.Decision > 0 && (e.Action == "change" || e.Action == "redo") &&
		e.Output != e.Input.Body && app > 0 && edit.Actor.ID == app &&
		edit.Edited && edit.ID != "" && edit.ID != e.Input.BodyEdit.ID &&
		!edit.At.IsZero() && !edit.At.Before(e.Input.BodyEdit.At)
}

// OutputRevision is the exact confirmed successor of the input.
func (e IssueRewrite) OutputRevision() IssueRevision {
	output := e.Input
	output.Body = e.Output
	output.BodyEdit = *e.Result
	output.BodyEdits++
	output.PreviousBodyEditID = e.Input.BodyEdit.ID
	return output
}

// Observe verifies that the intended body is the immediate successor of the
// saved input. A matching string on a different or ambiguous edit is unsafe.
func (e IssueRewrite) Observe(issue github.Issue, app int64) (*github.Attribution, bool) {
	rev, ok := RewriteRevision(issue)
	if !ok || !e.validResult(rev.BodyEdit, app) {
		return nil, false
	}
	e.Result = &rev.BodyEdit
	return e.Result, rev == e.OutputRevision()
}

// IssueAdmission is the admission decision and the evidence a rewrite can record.
// A qualifying label with no event ID can admit the issue but leaves Readiness empty.
type IssueAdmission struct {
	Admitted   bool
	Authorship bool
	Readiness  ReadinessApplication
}

// EvaluateIssue checks admission before a rewrite and finds the identified
// readiness application even when authorship also admits the issue.
func (a *Admitter) EvaluateIssue(ctx context.Context, issue github.Issue, readyLabel string) (IssueAdmission, error) {
	t, err := a.trust(ctx)
	if err != nil {
		return IssueAdmission{}, err
	}
	authorship, ready := ordinaryIssueAdmission(issue, t, readyLabel)
	if ready.Name == "" {
		ready, err = a.rewriteReadiness(ctx, issue, readyLabel, t)
		if err != nil {
			return IssueAdmission{}, err
		}
	}
	result := IssueAdmission{Admitted: authorship || ready.Name != "", Authorship: authorship}
	if ready.Event.ID != "" {
		result.Readiness = ready
	}
	return result, nil
}

func (a *Admitter) evaluateIssue(ctx context.Context, issue github.Issue, readyLabel string, t trust) (bool, error) {
	if authorship, ready := ordinaryIssueAdmission(issue, t, readyLabel); authorship || ready.Name != "" {
		return true, nil
	}
	ready, err := a.rewriteReadiness(ctx, issue, readyLabel, t)
	return ready.Name != "", err
}

func (a *Admitter) rewriteReadiness(ctx context.Context, issue github.Issue, readyLabel string, t trust) (ReadinessApplication, error) {
	event := issue.Labels[readyLabel]
	_, titleAt := lastWriter(issue.Author, issue.CreatedAt, issue.TitleEdit)
	if readyLabel == "" || event.ID == "" || !t.maintainer(event.Actor.ID) ||
		titleAt.IsZero() || !event.At.After(titleAt) || issue.BodyEdit.Actor.ID != t.app {
		return ReadinessApplication{}, nil
	}
	rev, ok := RewriteRevision(issue)
	store := a.heads.Store()
	if !ok || store == nil {
		return ReadinessApplication{}, nil
	}
	row, err := store.Get(ctx, controlplane.IssueKey(issue.Number))
	if err != nil || row.Revision == 0 {
		return ReadinessApplication{}, err
	}
	var history IssueRewriteHistory
	if err := json.Unmarshal(row.Data, &history); err != nil {
		return ReadinessApplication{}, fmt.Errorf("read rewrite history for issue #%d: %w", issue.Number, err)
	}
	ready := readinessApplication(readyLabel, event)
	if history.vouches(rev, ready, t) {
		return ready, nil
	}
	return ReadinessApplication{}, nil
}

func (h IssueRewriteHistory) vouches(rev IssueRevision, ready ReadinessApplication, t trust) bool {
	for i := len(h.IssueRewrites) - 1; i >= 0; i-- {
		e := h.IssueRewrites[i]
		if e.Result == nil || e.OutputRevision() != rev {
			continue
		}
		if e.Readiness != ready || !e.validResult(*e.Result, t.app) {
			return false
		}
		rev = e.Input
		if qualifies(ready.Event, t, rev.TitleEdit.At, rev.BodyEdit.At) {
			return true
		}
	}
	return false
}
