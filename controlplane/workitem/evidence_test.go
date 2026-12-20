package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

// Rejects a new POST on every change, a PATCH or lookup on unchanged evidence,
// reusing the first head's comment for a different head, and creating a duplicate
// when an earlier head returns.
func TestEvidenceFollowsCIHead(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	pr := &f.repo.prs[0]
	pr.HeadOID = initialGateHead
	f.pass()
	comments := f.repo.prComments[pr.Number]
	if len(comments) != 1 || f.repo.creates != 1 || f.repo.patches != 0 {
		t.Fatalf("initial publication = %+v, %d creates, %d patches", comments, f.repo.creates, f.repo.patches)
	}
	first := comments[0]
	assertEvidence(t, first, pr.Number, pr.HeadOID, "`ci` (`CI`): wait")
	if strings.Contains(first.Body, "[check run]") {
		t.Fatalf("waiting evidence contains a link without a URL: %s", first.Body)
	}
	reads := f.repo.commentReads
	f.pass()
	if f.repo.patches != 0 || f.repo.creates != 1 || f.repo.commentReads != reads {
		t.Fatal("unchanged evidence made a comment request")
	}

	const url = "https://example.test/check/45"
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 45, Name: "CI", AppSlug: "github-actions", Conclusion: "success", URL: url}}
	f.pass()
	comments = f.repo.prComments[pr.Number]
	if len(comments) != 1 || comments[0].ID != first.ID || f.repo.patches != 1 || f.repo.creates != 1 {
		t.Fatalf("updated publication = %+v, %d creates, %d patches", comments, f.repo.creates, f.repo.patches)
	}
	assertEvidence(t, comments[0], pr.Number, pr.HeadOID, "`ci` (`CI`): pass (`success`)", "[check run]("+url+")")
	first = comments[0]
	f.pass()
	if f.repo.patches != 1 || f.repo.commentReads != reads {
		t.Fatal("unchanged successful evidence made a comment request")
	}

	pr.HeadOID = firstGateHead
	f.repo.checkRuns = nil
	f.pass()
	comments = f.repo.prComments[pr.Number]
	if len(comments) != 2 || comments[0] != first || comments[1].ID == first.ID || f.repo.creates != 2 || f.repo.patches != 1 {
		t.Fatalf("publication after head move = %+v", comments)
	}
	assertEvidence(t, comments[1], pr.Number, pr.HeadOID, "`ci` (`CI`): wait")
	second := comments[1]

	// Returning to a previously published head with the same evidence is a no-op.
	pr.HeadOID = initialGateHead
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 45, Name: "CI", AppSlug: "github-actions", Conclusion: "success", URL: url}}
	f.pass()
	comments = f.repo.prComments[pr.Number]
	if len(comments) != 2 || comments[0] != first || comments[1] != second || f.repo.creates != 2 || f.repo.patches != 1 || f.repo.commentReads != reads {
		t.Fatalf("publication after returning to unchanged head = %+v", comments)
	}

	// A changed result on the returned head updates its original comment.
	const updatedURL = "https://example.test/check/46"
	f.repo.checkRuns[0].URL = updatedURL
	f.pass()
	comments = f.repo.prComments[pr.Number]
	if len(comments) != 2 || comments[0].ID != first.ID || comments[1] != second || f.repo.creates != 2 || f.repo.patches != 2 {
		t.Fatalf("publication after changed evidence on returned head = %+v", comments)
	}
	assertEvidence(t, comments[0], pr.Number, pr.HeadOID, "`ci` (`CI`): pass (`success`)", "[check run]("+updatedURL+")")
}

// Rejects creating twice after a create lands without a response, and accepting
// a matching marker on a comment from another account.
func TestEvidenceRecoversLostCreate(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	pr := f.repo.prs[0]
	forged := github.Comment{
		ID: 1, Author: github.Actor{ID: botAccount + 1},
		Body: issues.Marker(issues.ToolPrefix, evidenceKind, fmt.Sprintf("%d/%s", pr.Number, pr.HeadOID)),
	}
	f.repo.prComments = map[int][]github.Comment{pr.Number: {forged}}
	f.repo.createCommentErr = context.DeadlineExceeded
	f.repo.landCommentOnError = true
	f.pass()
	comments := f.repo.prComments[pr.Number]
	if len(comments) != 2 || f.repo.creates != 1 {
		t.Fatalf("lost create = %+v, %d creates", comments, f.repo.creates)
	}
	landed := comments[1]
	f.repo.createCommentErr = nil
	f.now = f.now.Add(time.Minute)
	f.pass()
	comments = f.repo.prComments[pr.Number]
	if len(comments) != 2 || comments[0] != forged || comments[1] != landed || f.repo.creates != 1 || f.repo.commentReads != 1 {
		t.Fatalf("recovered publication = %+v, %d creates, %d lookups", comments, f.repo.creates, f.repo.commentReads)
	}
	_, item := f.phase(WaitChecks)
	if item.Checks.Evidence.ObjectID != landed.ID || item.Checks.Published == "" {
		t.Fatalf("recovered checkpoint = %+v", item.Checks)
	}
	patches := f.repo.patches
	f.pass()
	if f.repo.patches != patches || f.repo.creates != 1 || f.repo.commentReads != 1 {
		t.Fatal("recovered evidence made further comment requests")
	}
}

// Rejects discarding an unresolved create intent when switching heads.
func TestEvidenceRecoversLostCreateAfterHeadMove(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	pr := &f.repo.prs[0]
	pr.HeadOID = initialGateHead
	f.repo.createCommentErr = context.DeadlineExceeded
	f.repo.landCommentOnError = true
	f.pass()
	first := f.repo.prComments[pr.Number][0]

	f.repo.createCommentErr = nil
	pr.HeadOID = firstGateHead
	f.pass()
	second := f.repo.prComments[pr.Number][1]

	pr.HeadOID = initialGateHead
	f.now = f.now.Add(time.Minute)
	f.pass()
	comments := f.repo.prComments[pr.Number]
	if len(comments) != 2 || comments[0] != first || comments[1] != second || f.repo.creates != 2 || f.repo.commentReads != 1 {
		t.Fatalf("publication after returning to unresolved head = %+v, %d creates, %d lookups", comments, f.repo.creates, f.repo.commentReads)
	}
}

// Rejects abandoning an unresolved create when the head changes, including
// when the current head has no CI evidence to publish.
func TestEvidenceCompletesCreateAfterHeadMove(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	pr := &f.repo.prs[0]
	pr.HeadOID = initialGateHead
	const url = "https://example.test/check/45"
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 45, Name: "CI", AppSlug: "github-actions", Conclusion: "success", URL: url}}
	f.repo.createCommentErr = context.DeadlineExceeded
	f.pass()
	if f.repo.creates != 1 || len(f.repo.prComments[pr.Number]) != 0 {
		t.Fatal("expected an ambiguous create that did not land")
	}

	pr.HeadOID = firstGateHead
	f.repo.createCommentErr = nil
	f.repo.checkRuns = nil
	f.repo.checkErr = context.DeadlineExceeded
	for range 5 {
		f.now = f.now.Add(5 * time.Minute)
		// The current head's check lookup fails, so it has no reportable gates.
		// Evidence publication must still advance the previous head.
		if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, f.repo.checkErr) {
			t.Fatalf("expected current head's check error, got %v", err)
		}
	}
	comments := f.repo.prComments[pr.Number]
	if len(comments) != 1 || f.repo.creates != 2 {
		t.Fatalf("superseded publication = %+v, %d creates", comments, f.repo.creates)
	}
	assertEvidence(t, comments[0], pr.Number, initialGateHead, "`ci` (`CI`): pass (`success`)", "[check run]("+url+")")
}

// Rejects dropping the watch when the repeated create's head is superseded,
// or ignoring a current head's checkpoint during an earlier head's lookup.
func TestEvidenceWatchSurvivesHeadMove(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	pr := &f.repo.prs[0]
	pr.HeadOID = initialGateHead
	f.repo.createCommentErr = context.DeadlineExceeded
	f.pass()
	f.repo.createCommentErr = nil
	for range 5 {
		f.now = f.now.Add(5 * time.Minute)
		f.pass()
	}
	_, item := f.phase(WaitChecks)
	if item.Checks.Evidence.RepeatedAt.IsZero() || !item.Checks.Evidence.Watching(f.now) {
		t.Fatalf("expected a repeated create under watch, got %+v", item.Checks.Evidence)
	}
	first := f.repo.prComments[pr.Number][0]

	pr.HeadOID = firstGateHead
	f.pass()
	second := f.repo.prComments[pr.Number][1]
	late := github.Comment{ID: 201, Body: first.Body, Author: first.Author}
	f.repo.prComments[pr.Number] = append(f.repo.prComments[pr.Number], late,
		github.Comment{ID: 202, Body: second.Body, Author: second.Author})
	f.now = f.now.Add(5 * time.Minute)
	f.pass()
	comments := f.repo.prComments[pr.Number]
	if len(comments) != 2 || comments[0] != first || comments[1] != second || f.repo.deletes != 2 {
		t.Fatalf("stray retirement = %+v, %d deletes", comments, f.repo.deletes)
	}
	events, err := f.store.Events(t.Context(), f.key)
	if err != nil || !slices.ContainsFunc(events, func(e controlplane.Event) bool {
		return strings.HasPrefix(e.Cause, "stray evidence comment 201 retired ")
	}) {
		t.Fatalf("missing stray retirement event: %+v (error %v)", events, err)
	}

	reads := f.repo.commentReads
	f.now = f.now.Add(time.Hour)
	f.pass()
	f.now = f.now.Add(5 * time.Minute)
	f.pass()
	if f.repo.commentReads != reads {
		t.Fatal("expired watch made further comment reads")
	}
}

// Rejects retaining a checkpoint for a comment whose update returns 404.
func TestEvidenceRecreatesDeletedComment(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	pr := f.repo.prs[0]
	f.pass()
	first := f.repo.prComments[pr.Number][0]
	delete(f.repo.prComments, pr.Number)
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 45, Name: "CI", AppSlug: "github-actions", Conclusion: "action_required"}}
	f.pass()
	if f.repo.patches != 1 || f.repo.creates != 1 || len(f.repo.prComments[pr.Number]) != 0 {
		t.Fatal("missing comment was not detected on update")
	}
	f.pass()
	comments := f.repo.prComments[pr.Number]
	if len(comments) != 1 || comments[0].ID == first.ID || f.repo.creates != 2 || f.repo.patches != 1 {
		t.Fatalf("replacement = %+v, %d creates, %d patches", comments, f.repo.creates, f.repo.patches)
	}
	assertEvidence(t, comments[0], pr.Number, pr.HeadOID, "`ci` (`CI`): error (`action_required`)", "Check concluded action_required.")
}

// Rejects publishing runner-gate placeholders and losing another CI gate row.
func TestRenderEvidenceIncludesOnlyCIResults(t *testing.T) {
	checks := headChecks{PR: 24, Head: initialGateHead, Gates: []ciGateResult{
		{Gate: "runner", Result: ciWait},
		{Gate: "ci", Check: "CI", Result: ciPass, Conclusion: "success"},
		{Gate: "integration", Check: "VM", Result: ciFail, Conclusion: "failure", URL: "https://example.test/check/42"},
	}}
	body := renderEvidence(checks)
	for _, want := range []string{"`ci` (`CI`): pass (`success`)", "`integration` (`VM`): fail (`failure`)", "[check run](https://example.test/check/42)"} {
		if !strings.Contains(body, want) {
			t.Errorf("evidence missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "runner") || strings.Count(body, "[check run]") != 1 {
		t.Fatalf("unexpected evidence rows: %s", body)
	}
}

// Rejects resetting the observed head's clock while upgrading a stored record,
// or using another PR's checkpoint when the same head is reported there.
func TestEvidencePRChangeKeepsHeadClock(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.pass()
	_, item := f.phase(WaitChecks)
	oldPR := item.Checks.PR
	firstObserved := item.Checks.FirstObservedAt
	f.now = f.now.Add(time.Minute)
	f.repo.prs[0].Number++
	f.pass()
	_, item = f.phase(WaitChecks)
	if item.Checks.PR != oldPR+1 || !item.Checks.FirstObservedAt.Equal(firstObserved) {
		t.Fatalf("same head on new PR = %+v", item.Checks)
	}
	if len(f.repo.prComments[oldPR]) != 1 || len(f.repo.prComments[oldPR+1]) != 1 || f.repo.creates != 2 || f.repo.patches != 0 {
		t.Fatalf("publication on changed PR = %+v", f.repo.prComments)
	}
	f.repo.prs[0].Number = oldPR
	f.pass()
	if len(f.repo.prComments[oldPR]) != 1 || len(f.repo.prComments[oldPR+1]) != 1 || f.repo.creates != 2 || f.repo.patches != 0 {
		t.Fatalf("publication after returning to old PR = %+v", f.repo.prComments)
	}
	legacy := itemRecord{Checks: &headChecks{Head: item.Checks.Head, FirstObservedAt: firstObserved}}
	if !legacy.observeCheckHead(&PRFact{Number: oldPR + 1, Head: item.Checks.Head}, f.now) ||
		legacy.Checks.PR != oldPR+1 || !legacy.Checks.FirstObservedAt.Equal(firstObserved) {
		t.Fatalf("upgraded head record = %+v", legacy.Checks)
	}
}

// Rejects returning a publication failure from step, which withdraws the lease.
func TestEvidenceFailureDoesNotWithdrawFix(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 45, Name: "CI", AppSlug: "github-actions", Conclusion: "action_required"}}
	f.repo.createCommentErr = &github.StatusError{Status: 422}
	if _, err := f.reconcile(t.Context(), f.key); err == nil {
		t.Fatal("publication refusal was not reported")
	}
	f.phase(ToFix)
	f.grant(implementer, 1)
}

func assertEvidence(t *testing.T, comment github.Comment, pr int, head string, want ...string) {
	t.Helper()
	key, ok := issues.MarkerKey(comment.Body, issues.ToolPrefix, evidenceKind)
	if !ok || key != fmt.Sprintf("%d/%s", pr, head) || comment.Author.ID != botAccount {
		t.Fatalf("invalid evidence marker or author: %+v", comment)
	}
	for _, part := range append(want, head) {
		if !strings.Contains(comment.Body, part) {
			t.Errorf("evidence missing %q: %s", part, comment.Body)
		}
	}
}
