package admission

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

// Reject treating the text, last writer or label timestamp alone as proof.
// The snapshot paths and the fresh brief path must agree about provenance.
func TestIssueAdmissionRevalidatesRewriteChain(t *testing.T) {
	e := setup(t)
	ctx := t.Context()
	a := e.admitter(maintainer)
	author := person(outsider)
	const original, changed, redone = "Do it", "Changed scope", "Redone scope"
	labels, applications := labelEvents(maintainer, ready, time.Minute)
	event := applications[0].(map[string]any)
	event["id"] = "ready-original"
	node := issueNode(author)
	node["labels"], node["timelineItems"] = labels, map[string]any{"nodes": applications}
	node["userContentEdits"] = map[string]any{"totalCount": 0, "nodes": []any{}}
	rename := map[string]any{"id": "rename-original", "createdAt": at(30 * time.Second), "actor": person(maintainer)}
	node["titleHistory"] = map[string]any{"nodes": []any{rename}}
	setIssue := func() github.Issue {
		t.Helper()
		e.mu.Lock()
		e.issue = node
		e.mu.Unlock()
		issue, err := a.cache.RefreshIssue(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		return issue
	}
	check := func(want bool) {
		t.Helper()
		issue := setIssue()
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
	save := func(edits ...IssueRewrite) {
		t.Helper()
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

	check(true)
	source := setIssue()
	input, ok := RewriteRevision(source)
	if !ok || input.Body != original {
		t.Fatalf("original revision = %+v, %t", input, ok)
	}
	_, readiness, err := a.EvaluateIssue(ctx, source, ready)
	if err != nil || readiness.Event.ID != "ready-original" {
		t.Fatalf("readiness = %+v, %v", readiness, err)
	}
	addEdit := func(id, text string, writer map[string]any, count int, when time.Duration) github.Issue {
		t.Helper()
		history := node["userContentEdits"].(map[string]any)
		entries := history["nodes"].([]any)
		if count == 1 {
			node["includesCreatedEdit"] = true
			entries = []any{map[string]any{"id": "creation", "editor": author, "editedAt": base}}
		}
		entries = append([]any{map[string]any{"id": id, "editor": writer, "editedAt": at(when)}}, entries...)
		node["userContentEdits"] = map[string]any{"totalCount": count + 1, "nodes": entries[:2]}
		node["editor"], node["body"], node["lastEditedAt"] = writer, text, at(when)
		return setIssue()
	}
	first := IssueRewrite{Decision: 2, Action: "change", Input: input, Readiness: readiness, Output: changed}
	appID := int64(botID)
	result := addEdit("change", changed, bot(), 1, 2*time.Minute)
	save(first)
	check(false)
	first.Result, ok = first.Observe(result, appID)
	if !ok {
		t.Fatal("could not verify the first App edit")
	}
	save(first)
	check(true)

	second := IssueRewrite{Decision: 4, Action: "redo", Input: first.OutputRevision(), Readiness: readiness, Output: redone}
	result = addEdit("redo", redone, bot(), 2, 3*time.Minute)
	second.Result, ok = second.Observe(result, appID)
	if !ok {
		t.Fatal("could not verify the second App edit")
	}
	save(second)
	check(false)
	split := first
	split.Action = "split"
	save(split, second)
	check(false)
	save(first, second)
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

	addEdit("unrelated", "unrelated text", author, 3, 3*time.Minute)
	addEdit("restored", redone, bot(), 4, 3*time.Minute)
	check(false)
	event["id"], event["createdAt"] = "ready-current", at(4*time.Minute)
	check(true)
	delete(node, "labels")
	node["author"] = person(maintainer)
	check(true)
}
