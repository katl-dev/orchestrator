package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/target"
)

const rewriteReady = "ready"

type rewriteIssueSource struct {
	*fakeRepository
	source github.Issue
}

func (g *rewriteIssueSource) RefreshIssue(context.Context, int) (github.Issue, error) {
	return g.source, nil
}

func rewriteMaterial(t *testing.T, f *fixture, issue github.Issue, previous *github.Attribution) *admission.Admitter {
	t.Helper()
	actorNode := func(actor github.Actor) map[string]any {
		kind := "User"
		if actor.Bot {
			kind = "Bot"
		}
		return map[string]any{"__typename": kind, "databaseId": actor.ID}
	}
	editNode := func(edit github.Attribution) map[string]any {
		return map[string]any{"id": edit.ID, "editedAt": edit.At, "editor": actorNode(edit.Actor)}
	}
	label := map[string]string{"name": rewriteReady}
	ready := issue.Labels[rewriteReady]
	node := map[string]any{
		"number":           issue.Number,
		"state":            issue.State,
		"title":            issue.Title,
		"body":             issue.Body,
		"createdAt":        issue.CreatedAt,
		"author":           actorNode(issue.Author),
		"issueFieldValues": map[string]any{"nodes": []any{}},
		"editor":           nil,
		"lastEditedAt":     nil,
		"labels":           map[string]any{"nodes": []map[string]string{label}},
		"timelineItems": map[string]any{"nodes": []map[string]any{
			{"id": ready.ID, "label": label, "createdAt": ready.At, "actor": actorNode(ready.Actor)},
		}},
	}
	edits := make([]map[string]any, 0, 2)
	if issue.BodyEdit.Edited {
		node["editor"] = actorNode(issue.BodyEdit.Actor)
		node["lastEditedAt"] = issue.BodyEdit.At
		edits = append(edits, editNode(issue.BodyEdit))
	}
	if previous != nil {
		if previous.ID != issue.BodyHistory.PreviousID {
			t.Fatalf("previous body edit ID = %q, want %q", previous.ID, issue.BodyHistory.PreviousID)
		}
		edits = append(edits, editNode(*previous))
	}
	node["userContentEdits"] = map[string]any{"totalCount": issue.BodyHistory.Count, "nodes": edits}
	data, err := json.Marshal(node)
	if err != nil {
		t.Fatal(err)
	}
	client := materialClientWithIssues(t, map[int]string{issue.Number: string(data)})
	return admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7})
}

func (g *rewriteIssueSource) applyBody(body string) {
	g.source.Body = body
	g.source.BodyEdit = github.Attribution{
		ID:     "app-write",
		Actor:  github.Actor{ID: botAccount, Bot: true},
		At:     g.source.CreatedAt.Add(2 * time.Minute),
		Edited: true,
	}
	g.source.BodyHistory = &github.BodyHistory{Count: 1}
}

func rewriteFixture(t *testing.T, action string, author int64, maintainers ...int64) (*fixture, *rewriteIssueSource) {
	t.Helper()
	f := setup(t)
	at := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	source := &rewriteIssueSource{
		fakeRepository: f.repo,
		source: github.Issue{
			Number:      issueNumber,
			State:       "OPEN",
			Title:       "Original title",
			Body:        "Original scope",
			Author:      github.Actor{ID: author},
			CreatedAt:   at,
			BodyHistory: &github.BodyHistory{},
			Labels: map[string]github.Attribution{
				rewriteReady: {ID: "ready-1", Actor: github.Actor{ID: 7}, At: at.Add(time.Minute)},
			},
		},
	}
	material := rewriteMaterial(t, f, source.source, nil)
	f.material = material
	input, err := material.IssueMaterial(t.Context(), issueNumber, rewriteReady)
	if err != nil || !input.Admitted || input.RewriteRevision == "" {
		t.Fatalf("original source material = %+v, %v", input, err)
	}
	d := triageDecision{
		Generation: 2,
		Result:     json.RawMessage(fmt.Sprintf(`{"action":%q}`, action)),
		Input: &controlplane.TriageInput{
			SourceRevision:  triageSourceRevision(input),
			RewriteRevision: input.RewriteRevision,
			Stop:            "stopped",
		},
		Replacement: "New scope\n\n**Done when:** New behaviour works.",
	}
	if err := recordTriageDecision(t.Context(), f.store, issueNumber, d); err != nil {
		t.Fatal(err)
	}
	client := materialClient(t)
	f.admitSource = admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), maintainers).EvaluateIssue
	f.issues = source
	return f, source
}

func readRewriteDecision(t *testing.T, f *fixture) (controlplane.Resource, itemRecord, *triageDecision) {
	t.Helper()
	return (triageFixture{fixture: f}).readDecision()
}

// A retained intent distinguishes a committed PATCH with a lost response from
// a write still owed. The retained decision must pass the scope check against
// its verified output before planning and refuse any other admitted revision.
// Reusing the real planner dispatch path must admit the confirmed output with
// the original label application, even if authorship also qualified before the
// rewrite and the author is now untrusted.
func TestTriageRewriteRecoversAndAdmitsPlanner(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		maintainers  []int64
	}{
		{"change/outsider", "change", []int64{7}},
		{"change/trusted author", "change", []int64{7, 8}},
		{"redo/outsider", "redo", []int64{7}},
		{"redo/trusted author", "redo", []int64{7, 8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, source := rewriteFixture(t, tc.action, 8, tc.maintainers...)
			row, item, d := readRewriteDecision(t, f)
			writes := 0
			lost := errors.New("response lost")
			f.editSource = func(_ context.Context, n int, body string) error {
				if n != issueNumber || body != d.Replacement {
					t.Fatalf("unexpected issue write %d: %q", n, body)
				}
				_, item, decision := readRewriteDecision(t, f)
				if intent := item.issueRewrite(decision.Generation); intent == nil || intent.Output != body || intent.Result != nil {
					t.Fatalf("write without pending intent: %+v", intent)
				}
				if recorded, err := f.store.StepRecorded(ctx, f.key, triageStep(decision.Generation)+":rewrite-intent"); err != nil || !recorded {
					t.Fatalf("write without a durable checkpoint: %t, %v", recorded, err)
				}
				writes++
				source.applyBody(body)
				return lost
			}
			if done, err := f.rewriteTriageBody(ctx, &row, item, d, rewriteReady); done || err != nil || writes != 0 {
				t.Fatalf("stage = %t, %v, %d writes", done, err, writes)
			}
			resume := func() error {
				r := newReconciler(f.store, f.newLeases(), f.budget, f.repo, source, f.material, nil)
				r.admitSource, r.editSource = f.admitSource, f.editSource
				row, item, d := readRewriteDecision(t, f)
				_, err := r.stepTriage(ctx, &row, item, d, Facts{}, target.Config{Work: target.Work{ReadyLabel: rewriteReady}})
				return err
			}
			if err := resume(); !errors.Is(err, lost) || writes != 1 {
				t.Fatalf("first write = %v, %d writes", err, writes)
			}
			if err := resume(); err != nil || writes != 1 {
				t.Fatalf("recovery = %v, %d writes", err, writes)
			}
			verifiedRow, item, d := readRewriteDecision(t, f)
			if edit := item.issueRewrite(d.Generation); edit == nil || edit.Result == nil || edit.Result.ID != "app-write" {
				t.Fatalf("missing App verification: %+v", edit)
			}
			f.material = rewriteMaterial(t, f, source.source, nil)
			if err := resume(); err != nil || writes != 1 {
				t.Fatalf("reconcile after verification = %v, %d writes", err, writes)
			}
			row, item, d = readRewriteDecision(t, f)
			if d.Progress.Refusal != "" || d.Progress.HoldRound != 0 || row.Revision != verifiedRow.Revision {
				t.Fatalf("scope check after verification: refusal %q, hold round %d, row revision %d, want %d",
					d.Progress.Refusal, d.Progress.HoldRound, row.Revision, verifiedRow.Revision)
			}
			nextTriage := controlplane.Grant{Role: triager}
			_, admitted, err := f.brief(ctx, item, Facts{}, &nextTriage, nil, 4, rewriteReady, "Done when")
			if err != nil || !admitted || nextTriage.Triage.RewriteRevision != item.issueRewrite(d.Generation).OutputRevision().Key() {
				t.Fatalf("triage did not bind the verified revision: %+v, %t, %v", nextTriage.Triage, admitted, err)
			}
			facts := Facts{Replan: Replan{Active: true}}
			phase, rule := Compute(facts)
			role := nextRole(phase, facts)
			if _, err := f.dispatch(ctx, f.key, item, facts, rule, role, 1, rewriteReady, nil, nil); err != nil {
				t.Fatalf("dispatch after verified rewrite: %v", err)
			}
			if grant := f.grant(planner, 1); !strings.Contains(grant.Brief, d.Replacement) {
				t.Fatalf("planner did not receive the verified replacement: %q", grant.Brief)
			}

			previous := source.source.BodyEdit
			maintainer := github.Actor{ID: 7}
			source.source.Body = "Maintainer revised scope"
			source.source.BodyEdit = github.Attribution{
				ID:     "maintainer-write",
				Actor:  maintainer,
				At:     previous.At.Add(time.Minute),
				Edited: true,
			}
			source.source.BodyHistory = &github.BodyHistory{Count: 2, PreviousID: previous.ID}
			source.source.Labels[rewriteReady] = github.Attribution{
				ID:    "ready-2",
				Actor: maintainer,
				At:    source.source.BodyEdit.At.Add(time.Minute),
			}
			f.material = rewriteMaterial(t, f, source.source, &previous)
			material, err := f.material.IssueMaterial(ctx, issueNumber, rewriteReady)
			if err != nil || !material.Admitted || material.RewriteRevision == "" {
				t.Fatalf("later source material = %+v, %v", material, err)
			}
			if err := resume(); err != nil || writes != 1 {
				t.Fatalf("reconcile after later edit = %v, %d writes", err, writes)
			}
			_, _, d = readRewriteDecision(t, f)
			if d.Progress.Refusal != "The admitted source scope changed after triage." {
				t.Fatalf("scope check after later edit: unexpected refusal %q", d.Progress.Refusal)
			}
		})
	}
}

// Reject refusing a trusted author's rewrite over a changed label, writing
// before the new evidence is durable, or keeping a removed application.
func TestTriageRewriteRefreshesReadinessForTrustedAuthor(t *testing.T) {
	for _, tc := range []struct {
		name, eventID string
	}{
		{"reapplied", "ready-reapplied"},
		{"removed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f, source := rewriteFixture(t, "redo", 8, 7, 8)
			row, item, d := readRewriteDecision(t, f)
			writes := 0
			f.editSource = func(_ context.Context, n int, body string) error {
				if n != issueNumber || body != d.Replacement {
					t.Fatalf("unexpected issue write %d: %q", n, body)
				}
				writes++
				source.applyBody(body)
				return nil
			}
			if done, err := f.rewriteTriageBody(ctx, &row, item, d, rewriteReady); done || err != nil || writes != 0 {
				t.Fatalf("stage = %t, %v, %d writes", done, err, writes)
			}
			row, item, d = readRewriteDecision(t, f)
			if edit := item.issueRewrite(d.Generation); edit == nil || edit.Readiness.Event.ID != "ready-1" {
				t.Fatalf("initial intent = %+v", edit)
			}
			var want admission.ReadinessApplication
			if tc.eventID == "" {
				delete(source.source.Labels, rewriteReady)
			} else {
				event := github.Attribution{ID: tc.eventID, Actor: github.Actor{ID: 7}, At: source.source.CreatedAt.Add(90 * time.Second)}
				source.source.Labels[rewriteReady] = event
				want = admission.ReadinessApplication{Name: rewriteReady, Event: event}
			}
			if done, err := f.rewriteTriageBody(ctx, &row, item, d, rewriteReady); done || err != nil || writes != 0 {
				t.Fatalf("refresh = %t, %v, %d writes", done, err, writes)
			}
			row, item, d = readRewriteDecision(t, f)
			if edit := item.issueRewrite(d.Generation); edit == nil || edit.Readiness != want || edit.Result != nil {
				t.Fatalf("refreshed intent = %+v, want readiness %+v", edit, want)
			}
			if done, err := f.rewriteTriageBody(ctx, &row, item, d, rewriteReady); !done || err != nil || writes != 1 {
				t.Fatalf("write = %t, %v, %d writes", done, err, writes)
			}
		})
	}
}

// Reject a stale trusted source even with restored text, and never confirm a
// later App edit over an intervening one as the response to this rewrite.
func TestTriageRewriteRefusesUnexpectedSourceRevisions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		author int64
		change func(*github.Issue, string)
	}{
		{"closed", 7, func(issue *github.Issue, _ string) { issue.State = "CLOSED" }},
		{
			"changed readiness",
			8,
			func(issue *github.Issue, _ string) {
				label := issue.Labels[rewriteReady]
				label.ID = "ready-reapplied"
				issue.Labels[rewriteReady] = label
			},
		},
		{
			"restored text",
			7,
			func(issue *github.Issue, _ string) {
				issue.BodyEdit = github.Attribution{ID: "restored", Actor: issue.Author, At: issue.CreatedAt, Edited: true}
				issue.BodyHistory = &github.BodyHistory{Count: 2, PreviousID: "unrelated"}
			},
		},
		{
			"matching output after unrelated edit",
			7,
			func(issue *github.Issue, output string) {
				issue.Body = output
				issue.BodyEdit = github.Attribution{ID: "app", Actor: github.Actor{ID: botAccount}, At: issue.CreatedAt, Edited: true}
				issue.BodyHistory = &github.BodyHistory{Count: 2, PreviousID: "unrelated"}
			},
		},
		{
			"matching output with no writer",
			7,
			func(issue *github.Issue, output string) {
				issue.Body = output
				issue.BodyEdit = github.Attribution{ID: "unknown", At: issue.CreatedAt, Edited: true}
				issue.BodyHistory = &github.BodyHistory{Count: 1}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, source := rewriteFixture(t, "redo", tc.author, 7)
			row, item, d := readRewriteDecision(t, f)
			if done, err := f.rewriteTriageBody(t.Context(), &row, item, d, rewriteReady); done || err != nil {
				t.Fatalf("stage = %t, %v", done, err)
			}
			tc.change(&source.source, d.Replacement)
			f.editSource = func(context.Context, int, string) error {
				t.Fatal("rewrote an unexpected source")
				return nil
			}
			row, item, d = readRewriteDecision(t, f)
			var refusal triageRefusal
			if done, err := f.rewriteTriageBody(t.Context(), &row, item, d, rewriteReady); done || !errors.As(err, &refusal) {
				t.Fatalf("unexpected revision = %t, %v", done, err)
			}
			_, item, d = readRewriteDecision(t, f)
			if item.issueRewrite(d.Generation).Result != nil {
				t.Fatal("unexpected edit was verified")
			}
		})
	}
}
