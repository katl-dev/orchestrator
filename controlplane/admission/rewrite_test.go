package admission

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

type rewriteFixture struct {
	*env
	node, event map[string]any
}

func newRewriteFixture(t *testing.T, author int64) rewriteFixture {
	t.Helper()
	labels, applications := labelEvents(maintainer, ready, time.Minute)
	event := applications[0].(map[string]any)
	event["id"] = "ready-original"
	node := issueNode(person(author))
	node["labels"], node["timelineItems"] = labels, map[string]any{"nodes": applications}
	node["userContentEdits"] = map[string]any{"totalCount": 0, "nodes": []any{}}
	return rewriteFixture{env: setup(t), node: node, event: event}
}

func (e rewriteFixture) read(t *testing.T, a *Admitter) github.Issue {
	t.Helper()
	e.mu.Lock()
	e.issue = e.node
	e.mu.Unlock()
	issue, err := a.cache.RefreshIssue(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	return issue
}

func (e rewriteFixture) check(t *testing.T, a *Admitter, want bool) {
	t.Helper()
	ctx := t.Context()
	issue := e.read(t, a)
	admitted, err := a.IssueAdmitted(ctx, issue, ready)
	if err != nil || admitted != want {
		t.Fatalf("snapshot admission = %v, %v, want %v", admitted, err, want)
	}
	listed, err := a.ListedMaterial(ctx, map[int]github.Issue{7: issue}, ready, nil)
	if err != nil || listed[7].Admitted != want {
		t.Fatalf("listed admission = %v, %v, want %v", listed, err, want)
	}
	m, err := a.IssueMaterial(ctx, 7, ready)
	if err != nil || m.Admitted != want || want && m.Body.String() != issue.Body {
		t.Fatalf("fresh admission = %+v, %v, want %v", m, err, want)
	}
}

func (e rewriteFixture) save(t *testing.T, edits ...IssueRewrite) {
	t.Helper()
	ctx := t.Context()
	key := controlplane.IssueKey(7)
	row, err := e.store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(IssueRewriteHistory{IssueRewrites: edits})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Write(ctx, key, controlplane.Change{ExpectedRevision: row.Revision, Phase: "admitted", Data: data, Cause: "fixture"}); err != nil {
		t.Fatal(err)
	}
}

func (e rewriteFixture) addEdit(id, body string, writer map[string]any, count int, when time.Duration) {
	history := e.node["userContentEdits"].(map[string]any)
	entries := history["nodes"].([]any)
	if count == 1 {
		e.node["includesCreatedEdit"] = true
		entries = []any{map[string]any{"id": "creation", "editor": e.node["author"], "editedAt": base}}
	}
	entries = append([]any{map[string]any{"id": id, "editor": writer, "editedAt": at(when)}}, entries...)
	e.node["userContentEdits"] = map[string]any{"totalCount": count + 1, "nodes": entries[:2]}
	e.node["editor"], e.node["body"], e.node["lastEditedAt"] = writer, body, at(when)
}

// Reject treating the text, last writer or label timestamp alone as proof.
// The snapshot paths and the fresh brief path must agree about provenance.
func TestIssueAdmissionRevalidatesRewriteChain(t *testing.T) {
	e := newRewriteFixture(t, outsider)
	a := e.admitter(maintainer)
	const original, changed, redone = "Do it", "Changed scope", "Redone scope"
	node, event := e.node, e.event
	labels := node["labels"]
	rename := map[string]any{"id": "rename-original", "createdAt": at(30 * time.Second), "actor": person(maintainer)}
	node["titleHistory"] = map[string]any{"nodes": []any{rename}}
	check := func(want bool) {
		t.Helper()
		e.check(t, a, want)
	}
	check(true)
	source := e.read(t, a)
	input, ok := RewriteRevision(source)
	if !ok || input.Body != original {
		t.Fatalf("original revision = %+v, %t", input, ok)
	}
	assessment, err := a.EvaluateIssue(t.Context(), source, ready)
	readiness := assessment.Readiness
	if err != nil || !assessment.Admitted || assessment.Authorship || readiness.Event.ID != "ready-original" {
		t.Fatalf("rewrite admission = %+v, %v", assessment, err)
	}

	first := IssueRewrite{Decision: 2, Action: "change", Input: input, Readiness: readiness, Output: changed}
	appID := int64(botID)
	e.addEdit("change", changed, bot(), 1, 2*time.Minute)
	e.save(t, first)
	check(false)
	first.Result, ok = first.Observe(e.read(t, a), appID)
	if !ok {
		t.Fatal("could not verify the first App edit")
	}
	e.save(t, first)
	check(true)

	second := IssueRewrite{Decision: 4, Action: "redo", Input: first.OutputRevision(), Readiness: readiness, Output: redone}
	e.addEdit("redo", redone, bot(), 2, 3*time.Minute)
	second.Result, ok = second.Observe(e.read(t, a), appID)
	if !ok {
		t.Fatal("could not verify the second App edit")
	}
	e.save(t, second)
	check(false)
	split := first
	split.Action = "split"
	e.save(t, split, second)
	check(false)
	e.save(t, first, second)
	check(true)

	predecessor := node["userContentEdits"].(map[string]any)["nodes"].([]any)[1].(map[string]any)
	predecessor["id"] = "other-edit"
	check(false)
	predecessor["id"] = "change"
	check(true)

	a = e.admitter()
	check(false)
	a = e.admitter(maintainer)
	delete(node, "labels")
	check(false)
	node["labels"] = labels
	event["id"] = "ready-reapplied"
	check(false)
	event["id"] = "ready-original"

	rename["id"] = "renamed-and-restored"
	check(false)
	rename["id"] = "rename-original"
	check(true)

	node["editor"] = nil
	check(false)
	node["editor"] = bot()
	node["body"] = "unverified output"
	check(false)
	node["body"] = redone
	check(true)

	e.addEdit("unrelated", "unrelated text", person(outsider), 3, 3*time.Minute)
	e.addEdit("restored", redone, bot(), 4, 3*time.Minute)
	check(false)
	event["id"], event["createdAt"] = "ready-current", at(4*time.Minute)
	check(true)
	delete(node, "labels")
	node["author"] = person(maintainer)
	check(true)
}

// Reject dropping readiness in favour of authorship on either the first or
// second rewrite, and carrying a label through an unrelated human edit.
func TestIssueAdmissionPreservesIndependentReadinessThroughRewrites(t *testing.T) {
	const authorID int64 = 40
	e := newRewriteFixture(t, authorID)
	trusted := e.admitter(maintainer, authorID)
	labellerOnly := e.admitter(maintainer)
	untrusted := e.admitter()
	var history []IssueRewrite
	for i, action := range []string{"change", "redo"} {
		source := e.read(t, trusted)
		assessment, err := trusted.EvaluateIssue(t.Context(), source, ready)
		if err != nil || !assessment.Admitted || !assessment.Authorship || assessment.Readiness.Event.ID != "ready-original" {
			t.Fatalf("%s admission = %+v, %v", action, assessment, err)
		}
		input, ok := RewriteRevision(source)
		if !ok {
			t.Fatalf("%s input has no rewrite revision", action)
		}
		edit := IssueRewrite{Decision: int64(i + 1), Action: action, Input: input, Readiness: assessment.Readiness, Output: "Scope after " + action}
		e.addEdit(action, edit.Output, bot(), i+1, time.Duration(i+2)*time.Minute)
		edit.Result, ok = edit.Observe(e.read(t, trusted), botID)
		if !ok {
			t.Fatalf("could not verify the %s App edit", action)
		}
		history = append(history, edit)
		e.save(t, history...)
		e.check(t, labellerOnly, true)
		e.check(t, untrusted, false)
	}

	e.addEdit("human", "Human scope edit", person(authorID), 3, 4*time.Minute)
	assessment, err := trusted.EvaluateIssue(t.Context(), e.read(t, trusted), ready)
	if err != nil || assessment != (IssueAdmission{Admitted: true, Authorship: true}) {
		t.Fatalf("admission after a human edit = %+v, %v", assessment, err)
	}
}

// A qualifying label without an event ID can admit text but cannot support a
// recorded rewrite. Reject treating its missing ID as a change to either rule.
func TestIssueAdmissionOmitsUnidentifiedReadiness(t *testing.T) {
	e := newRewriteFixture(t, outsider)
	delete(e.event, "id")
	a := e.admitter(maintainer)
	assessment, err := a.EvaluateIssue(t.Context(), e.read(t, a), ready)
	if err != nil || assessment != (IssueAdmission{Admitted: true}) {
		t.Fatalf("admission with no readiness event ID = %+v, %v", assessment, err)
	}
	e.check(t, a, true)
}
