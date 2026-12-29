package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/queue"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

const (
	deliveryTitle   = "Fix the parser"
	deliverySummary = "Reuse the registry parser."
	deliveryRisk    = "Registry inputs may differ."
	deliveryHead    = "2222222222222222222222222222222222222222"
)

func implementerResult(summary, risk string) string {
	return rolestest.Implementer(map[string]any{
		"summary": summary,
		"commit":  map[string]string{"subject": deliveryTitle, "body": "Explain the parser fix."},
		"risks":   []string{risk},
	})
}

func (f *fixture) endDelivery(role, result string, outcome controlplane.PushOutcome) string {
	f.t.Helper()
	return f.endGrantedDelivery(controlplane.Grant{Role: role}, result, outcome)
}

// endGrantedDelivery ends a delivery granted with grant's role and facts.
func (f *fixture) endGrantedDelivery(grant controlplane.Grant, result string, outcome controlplane.PushOutcome) string {
	f.t.Helper()
	id := f.pushDelivery(grant, outcome)
	// Use the store directly so the controller can see a pending push even
	// though the lease API normally defers accepting its result.
	if _, apply, err := f.store.EndAttempt(f.t.Context(), id, *harnessResult(f.t, result)); !apply || err != nil {
		f.t.Fatalf("end attempt = %t, %v", apply, err)
	}
	return id
}

func (f *fixture) pushDelivery(grant controlplane.Grant, outcome controlplane.PushOutcome) string {
	f.t.Helper()
	ctx := f.t.Context()
	grant.Runner, grant.Grace, grant.WorkItem = "worker", time.Hour, f.key.ID
	grant.WritesBranch, grant.Branch = true, Branch(issueNumber)
	attempt, err := f.store.GrantAttempt(ctx, grant)
	if err != nil {
		f.t.Fatal(err)
	}
	f.recordDeliveryPush(attempt.ID, outcome)
	return attempt.ID
}

func (f *fixture) recordDeliveryPush(id string, outcome controlplane.PushOutcome) {
	f.t.Helper()
	ctx := f.t.Context()
	push := controlplane.Push{AttemptID: id, Number: 1, Kind: controlplane.PushPassing, Commit: deliveryHead}
	if got, move, err := f.store.RecordPush(ctx, push); got != controlplane.PushPending || !move || err != nil {
		f.t.Fatalf("record push = %s, %t, %v", got, move, err)
	}
	if outcome != controlplane.PushPending {
		if err := f.store.RecordPushOutcome(ctx, id, push.Number, outcome); err != nil {
			f.t.Fatal(err)
		}
	}
	if outcome == controlplane.PushMoved {
		f.repo.branch = push.Commit
	}
}

func (f *fixture) deliveryState(id string, state measures.State, outcome measures.Outcome) {
	f.t.Helper()
	attempt, err := f.store.Attempt(f.t.Context(), id)
	if err != nil || attempt.State != state || attempt.Outcome != outcome {
		f.t.Fatalf("attempt state = %s/%s, want %s/%s (error %v)", attempt.State, attempt.Outcome, state, outcome, err)
	}
}

func (f *fixture) publishedPR() queue.Text {
	f.t.Helper()
	row, err := f.store.Get(f.t.Context(), f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	published, err := PullRequestText(row)
	if err != nil {
		f.t.Fatal(err)
	}
	return published
}

// Settling with a pending push would acknowledge the result and free its slot
// before the WorkItem has a pull request.
func TestWorkItemPublishesOnlyAfterCheckedPushMoves(t *testing.T) {
	f := setup(t)
	f.moveBranch = func(context.Context, controlplane.Key) (time.Duration, error) { return 0, nil }
	id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushPending)
	f.pass()
	f.phase(AtWork)
	f.noGrant()
	f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
	if f.repo.prCreates != 0 || f.publishedPR() != (queue.Text{}) {
		t.Fatalf("published before push moved: %+v", f.repo.prs)
	}
	f.repo.branch = deliveryHead
	if err := f.store.RecordPushOutcome(t.Context(), id, 1, controlplane.PushMoved); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	if f.repo.prCreates != 1 || len(f.repo.prs) != 1 {
		t.Fatalf("got %d creates and %d pull requests after push moved", f.repo.prCreates, len(f.repo.prs))
	}
	pr := f.repo.prs[0]
	wantBody := fmt.Sprintf("%s\n\nRisks:\n\n- %s\n\nRefs #7\n\n%s", deliverySummary, deliveryRisk,
		issues.Marker(issues.ToolPrefix, "pull-request", "7/"+id))
	want := queue.Text{PR: pr.Number, Title: deliveryTitle, Body: wantBody}
	if pr.HeadOID != deliveryHead || pr.Title != want.Title || pr.Body != want.Body || f.publishedPR() != want {
		t.Fatalf("published PR = %+v, recorded = %+v, want %+v", pr, f.publishedPR(), want)
	}

	restartPlanController(f)
	f.pass()
	before, err := f.store.Get(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	after, err := f.store.Get(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	f.noGrant()
	if f.repo.prCreates != 1 || f.repo.prEdits != 0 || before.Revision != after.Revision || f.publishedPR() != want {
		t.Fatalf("replay made a write: %d creates, %d edits, revisions %d then %d",
			f.repo.prCreates, f.repo.prEdits, before.Revision, after.Revision)
	}
}

func TestWorkItemSettlesDeliveryWithHeldPush(t *testing.T) {
	f := setup(t)
	id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushHeld)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	if f.repo.prCreates != 0 || f.repo.prEdits != 0 || f.publishedPR() != (queue.Text{}) {
		t.Fatal("published a delivery whose push was held")
	}
}

// Strict validation of a historical delivery would settle it failed instead
// of publishing its checked push.
func TestWorkItemPublishesHistoricalDelivery(t *testing.T) {
	f := setup(t)
	const body = `{"status":"done","summary":"Reuse the registry parser.","commit":{"subject":"Fix the parser","body":"Explain the parser fix."},"risks":["Registry inputs may differ."],"decisions":[],"follow_ups":[],"need":null,"workflow":null,"journey":null}`
	id := f.endDelivery(implementer, body, controlplane.PushMoved)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	if f.repo.prCreates != 1 || len(f.repo.prs) != 1 {
		t.Fatalf("historical delivery published %d pull requests", f.repo.prCreates)
	}
	pr := f.repo.prs[0]
	wantBody := fmt.Sprintf("%s\n\nRisks:\n\n- %s\n\nRefs #7\n\n%s", deliverySummary, deliveryRisk,
		issues.Marker(issues.ToolPrefix, "pull-request", "7/"+id))
	want := queue.Text{PR: pr.Number, Title: deliveryTitle, Body: wantBody}
	if pr.HeadOID != deliveryHead || pr.Title != want.Title || pr.Body != want.Body || f.publishedPR() != want {
		t.Fatalf("published PR = %+v, recorded = %+v, want %+v", pr, f.publishedPR(), want)
	}
}

// Reject labelling a stale PR head, labelling when either path rule misses,
// and revisiting the label decision for a head already published.
func TestWorkItemLabelsOpenedPullRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		diff    github.ChangedPaths
		match   bool
		present bool
	}{
		{"match", github.ChangedPaths{Paths: []string{"nodes/disk.nix"}}, true, false},
		{"label paths miss", github.ChangedPaths{Paths: []string{"nodes/doc.md"}}, false, false},
		{"gate paths miss", github.ChangedPaths{Paths: []string{"docs/disk.nix"}}, false, false},
		{"preserve label", github.ChangedPaths{Paths: []string{"nodes/doc.md"}}, false, true},
		{"truncated", github.ChangedPaths{Paths: []string{"docs/doc.md"}, Truncated: true}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			configureOpenGate(f)
			f.repo.changedPaths = tc.diff
			f.repo.afterCreatePullRequest = func() {
				f.repo.prs[0].HeadOID = defaultHead
				f.repo.prs[0].Labels = []string{"maintainer"}
				if tc.present {
					f.repo.prs[0].Labels = append(f.repo.prs[0].Labels, "vmtest")
				}
			}
			id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
			f.pass()
			f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
			wantWrites := []string{"create"}
			wantLabels := []string{"maintainer"}
			if tc.match {
				wantWrites = append(wantWrites, "label:vmtest")
			}
			if tc.match || tc.present {
				wantLabels = append(wantLabels, "vmtest")
			}
			if !slices.Equal(f.repo.writes, wantWrites) ||
				!slices.Equal(f.repo.prs[0].Labels, wantLabels) {
				t.Fatalf("writes %v, want %v, labels %v", f.repo.writes, wantWrites, f.repo.prs[0].Labels)
			}
			if f.repo.diffReads != 1 || f.repo.diffBase != "trunk" || f.repo.diffHead != deliveryHead {
				t.Fatalf("compared %s...%s (%d reads), want trunk...%s", f.repo.diffBase, f.repo.diffHead, f.repo.diffReads, deliveryHead)
			}
			attempt, err := f.store.Attempt(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			restartPlanController(f)
			// Repeat once with the label present and once after its removal.
			for _, labels := range [][]string{wantLabels, {"maintainer"}} {
				f.repo.prs[0].Labels = slices.Clone(labels)
				if ready, _, err := f.publishDelivery(t.Context(), f.key, issueNumber, attempt); err != nil || !ready {
					t.Fatalf("repeat publication = %t, %v", ready, err)
				}
				if !slices.Equal(f.repo.writes, wantWrites) || f.repo.diffReads != 1 ||
					!slices.Equal(f.repo.prs[0].Labels, labels) {
					t.Fatalf("repeat made writes %v, diff reads %d, labels %v", f.repo.writes, f.repo.diffReads, f.repo.prs[0].Labels)
				}
			}
		})
	}
}

func configureOpenGate(f *fixture) {
	f.t.Helper()
	// The fake opens against trunk.
	if err := f.store.RecordTarget([]byte(strings.ReplaceAll(gateTargetWithPaths, "release/*", "trunk")), defaultHead); err != nil {
		f.t.Fatal(err)
	}
}

// Reject applying labels only when the create POST succeeds in this pass.
func TestWorkItemRetriesOpenGateLabels(t *testing.T) {
	for _, tc := range []struct {
		name               string
		interrupt, restart bool
	}{
		{"failed label", false, false},
		{"failed label then restart", false, true},
		{"restart before label", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			configurePriorityDisplay(f, strings.ReplaceAll(gateTargetWithPaths, "release/*", "trunk"))
			f.repo.changedPaths = github.ChangedPaths{Paths: []string{"nodes/disk.nix"}}
			id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
			failure := errors.New("interrupted publication")
			if tc.interrupt {
				f.repo.refreshPRErr = failure
			} else {
				f.repo.labelErr = failure
			}
			if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, failure) {
				t.Fatalf("publication error = %v, want %v", err, failure)
			}
			_, item := f.phase(AtWork)
			if !slices.Equal(f.repo.writes, []string{"create"}) || f.repo.prCreates != 1 ||
				item.Opens[id].ObjectID != int64(f.repo.prs[0].Number) || f.publishedPR() != (queue.Text{}) {
				t.Fatalf("interrupted publication writes %v, checkpoint %+v, published %+v", f.repo.writes, item.Opens[id], f.publishedPR())
			}
			f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
			f.repo.refreshPRErr = nil
			f.repo.labelErr = nil
			if tc.restart {
				restartPlanController(f)
			}
			f.pass()
			f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
			if !slices.Equal(f.repo.writes, []string{"create", "label:vmtest"}) ||
				f.repo.prCreates != 1 || !slices.Equal(f.repo.prs[0].Labels, []string{"vmtest"}) ||
				f.publishedPR().PR != f.repo.prs[0].Number {
				t.Fatalf("recovered publication writes %v, PRs %+v, published %+v", f.repo.writes, f.repo.prs, f.publishedPR())
			}
			f.pass()
			if !slices.Equal(f.repo.writes, []string{"create", "label:vmtest", "label:priority/p1"}) {
				t.Fatalf("writes after priority reconciliation = %v", f.repo.writes)
			}
		})
	}
}

// Reject replaying a completed label write after another gate's label fails,
// including when the controller restarts between passes.
func TestWorkItemKeepsAppliedOpenGateLabelsAcrossFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restart bool
	}{
		{"retry", false},
		{"restart", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			config := gateTarget + `
[gates.disk]
checks = [{base = "release/*", name = "Disk CI"}]
label = {name = "disktest", paths = ["**/disk.*"]}
timeout = "1h"
`
			if err := f.store.RecordTarget([]byte(strings.ReplaceAll(config, "release/*", "trunk")), defaultHead); err != nil {
				t.Fatal(err)
			}
			f.repo.changedPaths = github.ChangedPaths{Paths: []string{"nodes/disk.nix"}}
			id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
			failure := errors.New("interrupted publication")
			f.repo.labelErr = failure
			f.repo.labelErrFor = "vmtest"
			if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, failure) {
				t.Fatalf("publication error = %v, want %v", err, failure)
			}
			if !slices.Equal(f.repo.writes, []string{"create", "label:disktest"}) ||
				!slices.Equal(f.repo.prs[0].Labels, []string{"disktest"}) {
				t.Fatalf("interrupted publication writes %v, PRs %+v", f.repo.writes, f.repo.prs)
			}
			f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
			f.repo.prs[0].Labels = nil
			f.repo.labelErr = nil
			if tc.restart {
				restartPlanController(f)
			}
			f.pass()
			f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
			if !slices.Equal(f.repo.writes, []string{"create", "label:disktest", "label:vmtest"}) ||
				!slices.Equal(f.repo.prs[0].Labels, []string{"vmtest"}) {
				t.Fatalf("recovered publication writes %v, PRs %+v", f.repo.writes, f.repo.prs)
			}
		})
	}
}

// Reject replaying a checkpointed label shared by matching gates, including
// when the gates use different spellings of the same label.
func TestWorkItemRespectsSharedGateLabelRemoval(t *testing.T) {
	f := setup(t)
	config := gateTarget + `
[gates.vm_companion]
checks = [{base = "release/*", name = "Companion CI"}]
label = {name = "other", paths = ["**/disk.*"]}
timeout = "1h"
[gates.vm_disk]
checks = [{base = "release/*", name = "Disk CI"}]
label = {name = "VMTest", paths = ["**/disk.*"]}
timeout = "1h"
`
	if err := f.store.RecordTarget([]byte(strings.ReplaceAll(config, "release/*", "trunk")), defaultHead); err != nil {
		t.Fatal(err)
	}
	f.repo.changedPaths = github.ChangedPaths{Paths: []string{"nodes/disk.nix"}}
	f.repo.afterCreatePullRequest = func() { f.repo.prs[0].Labels = []string{"other"} }
	id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	isShared := func(label string) bool { return issues.SameLabel(label, "vmtest") }
	seenShared := false
	f.repo.beforeEnsureLabel = func(label string) {
		_, item := f.phase(AtWork)
		checkpointed := slices.ContainsFunc(item.OpenLabels[id], isShared)
		if isShared(label) {
			if seenShared || checkpointed {
				t.Fatalf("repeated shared label write %q after checkpoint %v", label, item.OpenLabels[id])
			}
			seenShared = true
			return
		}
		// The companion gate sorts between the shared gates. Its existing
		// label lets us simulate a removal after the first checkpoint.
		if label != "other" || !checkpointed || !slices.ContainsFunc(f.repo.prs[0].Labels, isShared) {
			t.Fatalf("label %q at checkpoint %v with live labels %v", label, item.OpenLabels[id], f.repo.prs[0].Labels)
		}
		f.repo.prs[0].Labels = slices.DeleteFunc(f.repo.prs[0].Labels, isShared)
	}
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	if !slices.Equal(f.repo.writes, []string{"create", "label:vmtest"}) ||
		!slices.Equal(f.repo.prs[0].Labels, []string{"other"}) {
		t.Fatalf("publication writes %v, labels %v", f.repo.writes, f.repo.prs[0].Labels)
	}
}

// A lagging branch list after settlement must not lease another implementer
// from the default branch, even when the original plan is still in force.
func TestWorkItemDoesNotRedispatchWhilePullRequestListingLags(t *testing.T) {
	f := setup(t)
	if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 1, Text: planText}); err != nil {
		t.Fatal(err)
	}
	id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)

	f.repo.hideBranchPRs = true
	restartPlanController(f)
	f.pass()
	f.phase(WaitChecks)
	f.noGrant()

	// A confirmed closure, even while the list lags, permits a new delivery.
	f.repo.prs[0].State = "CLOSED"
	f.pass()
	grant := f.grant(implementer, 2)
	if grant.StartHead != defaultHead {
		t.Fatalf("checkout head after closure = %q, want %q", grant.StartHead, defaultHead)
	}
}

// A duplicate create refusal can identify an earlier delivery's open PR
// that the store had no published copy of.
func TestWorkItemRecoversDuplicateCreateOfEarlierPullRequest(t *testing.T) {
	f := setup(t)
	const first = "earlier-attempt"
	original := queue.Text{
		PR:    42,
		Title: deliveryTitle,
		Body: deliverySummary + "\n\nRisks:\n\n- " + deliveryRisk +
			"\n\nRefs #7\n\n" + issues.Marker(issues.ToolPrefix, "pull-request", "7/"+first),
	}
	f.repo.prs = []github.PR{{
		Number:  original.PR,
		Title:   original.Title,
		Body:    original.Body,
		State:   "OPEN",
		Author:  github.Actor{ID: botAccount},
		BaseRef: "trunk",
		HeadRef: Branch(issueNumber),
	}}

	const summary = "Handle the empty input too."
	second := f.endDelivery(implementer, implementerResult(summary, deliveryRisk), controlplane.PushMoved)
	f.repo.hideBranchPRs = true
	f.pass()
	_, item := f.phase(AtWork)
	if !item.Opens[second].Landed || f.repo.prCreates != 1 || len(f.repo.prs) != 1 {
		t.Fatalf("expected duplicate refusal, got %+v with %d creates and %d PRs", item.Opens[second], f.repo.prCreates, len(f.repo.prs))
	}
	f.deliveryState(second, measures.StateEnded, measures.OutcomeDone)

	f.repo.hideBranchPRs = false
	// A closed PR with the pending key must take precedence over the older
	// open PR, but a marker on someone else's PR must not prevent its update.
	pendingKey := attemptKey(issueNumber, second)
	f.repo.prs = append(f.repo.prs, github.PR{
		Number: 43,
		State:  "CLOSED",
		Author: github.Actor{ID: botAccount},
		Body:   issues.Marker(issues.ToolPrefix, pullRequestKind, pendingKey),
	})
	if pr, err := f.openAppPullRequest(t.Context(), item, pendingKey); err != nil || !reflect.DeepEqual(pr, github.PR{}) {
		t.Fatalf("closed PR with pending key: selected %+v, want empty PR (error %v)", pr, err)
	}
	f.repo.prs[1].Author.ID = botAccount + 1
	if pr, err := f.openAppPullRequest(t.Context(), item, pendingKey); err != nil || pr.Number != original.PR {
		t.Fatalf("foreign PR with pending key: selected %+v, want PR #%d (error %v)", pr, original.PR, err)
	}

	restartPlanController(f)
	f.pass()
	f.deliveryState(second, measures.StateSettled, measures.OutcomeDone)
	want := queue.Text{PR: original.PR, Title: original.Title, Body: strings.Replace(original.Body, deliverySummary, summary, 1)}
	pr := f.repo.prs[0]
	marker, ok := issues.MarkerKey(pr.Body, issues.ToolPrefix, "pull-request")
	if !ok || marker != "7/"+first || f.publishedPR() != want ||
		pr.Number != want.PR || pr.Title != want.Title || pr.Body != want.Body {
		t.Fatalf("recovered PR = %+v, published = %+v, want %+v with original marker", pr, f.publishedPR(), want)
	}
	f.pass()
	if f.repo.prCreates != 1 || f.repo.prEdits != 1 {
		t.Fatalf("recovery made %d create calls and %d edit calls", f.repo.prCreates, f.repo.prEdits)
	}
}

// A published PR that is absent from the branch list is still an update
// target. Replaying the same text must not attempt even a refused create.
func TestWorkItemPublishesToKnownPullRequestWhileListingLags(t *testing.T) {
	f := setup(t)
	f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	original := f.publishedPR()
	f.repo.hideBranchPRs = true
	restartPlanController(f)

	id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	if f.repo.prCreates != 1 || f.repo.prEdits != 0 || f.publishedPR() != original {
		t.Fatalf("identical delivery made %d creates and %d edits, published %+v", f.repo.prCreates, f.repo.prEdits, f.publishedPR())
	}
	const summary = "Handle the empty input too."
	id = f.endDelivery(implementer, implementerResult(summary, deliveryRisk), controlplane.PushMoved)
	// Interrupt after recording the update but before acknowledging the result.
	attempt, err := f.store.Attempt(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if ready, _, err := f.publishDelivery(t.Context(), f.key, issueNumber, attempt); err != nil || !ready {
		t.Fatalf("publish = %t, %v", ready, err)
	}
	f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
	restartPlanController(f)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	want := queue.Text{PR: original.PR, Title: original.Title, Body: strings.Replace(original.Body, deliverySummary, summary, 1)}
	if f.repo.prCreates != 1 || f.repo.prEdits != 1 || f.publishedPR() != want {
		t.Fatalf("changed delivery made %d creates and %d edits, published %+v", f.repo.prCreates, f.repo.prEdits, f.publishedPR())
	}
}

func TestWorkItemEditsDeliveryInPlace(t *testing.T) {
	f := setup(t)
	first := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	original := f.publishedPR()

	result := rolestest.Debugger(map[string]any{
		"commit":    map[string]string{"subject": "Handle empty input", "body": "Skip empty input in the parser."},
		"cause":     "The parser read an empty input.",
		"ruled_out": "The registry was available.",
	})
	second := f.endDelivery(debugger, result, controlplane.PushMoved)
	f.repo.editPullRequestErr = context.DeadlineExceeded
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("edit error = %v, want deadline", err)
	}
	f.deliveryState(second, measures.StateEnded, measures.OutcomeDone)
	if f.publishedPR() != original {
		t.Fatal("recorded title and body before recovering the edit")
	}
	restartPlanController(f)
	f.repo.hideBranchPRs = true
	f.pass()
	f.deliveryState(second, measures.StateSettled, measures.OutcomeDone)
	want := queue.Text{
		PR:    original.PR,
		Title: "Handle empty input",
		Body:  "Skip empty input in the parser.\n\nRefs #7\n\n" + issues.Marker(issues.ToolPrefix, "pull-request", "7/"+first),
	}
	if got := f.publishedPR(); got != want {
		t.Fatalf("published = %+v, want %+v", got, want)
	}

	// A separate delivery with the same result should compare equal even
	// though its attempt ID differs from the PR's original marker.
	third := f.endDelivery(debugger, result, controlplane.PushMoved)
	f.pass()
	f.deliveryState(third, measures.StateSettled, measures.OutcomeDone)
	if f.repo.prCreates != 1 || f.repo.prEdits != 1 || f.publishedPR() != want {
		t.Fatalf("got %d creates and %d edits, published %+v", f.repo.prCreates, f.repo.prEdits, f.publishedPR())
	}
}

// A successful PATCH must not settle or record a foreign edit that landed
// before the read-back.
func TestWorkItemRepairsForeignPullRequestEdit(t *testing.T) {
	f := setup(t)
	f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	original := f.publishedPR()
	const summary = "Handle the empty input too."
	id := f.endDelivery(implementer, implementerResult(summary, deliveryRisk), controlplane.PushMoved)
	f.repo.afterEditPullRequest = func() {
		f.repo.prs[0].Title = "Ask @someone"
		f.repo.afterEditPullRequest = nil
	}
	if after, err := f.reconcile(t.Context(), f.key); err != nil || after != interval {
		t.Fatalf("reconcile = (%v, %v), want a retry in %v", after, err, interval)
	}
	f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
	if got := f.publishedPR(); got != original || f.repo.prEdits != 1 {
		t.Fatalf("published = %+v, want original %+v after one edit (got %d)", got, original, f.repo.prEdits)
	}

	f.now = f.now.Add(interval)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	want := queue.Text{PR: original.PR, Title: original.Title, Body: strings.Replace(original.Body, deliverySummary, summary, 1)}
	pr := f.repo.prs[0]
	if f.publishedPR() != want || pr.Title != want.Title || pr.Body != want.Body || f.repo.prCreates != 1 || f.repo.prEdits != 2 {
		t.Fatalf("repaired PR = %+v, published %+v, want %+v with one create and two edits (got %d and %d)",
			pr, f.publishedPR(), want, f.repo.prCreates, f.repo.prEdits)
	}
}

// Recording a normalized title would adopt text that the control plane did
// not validate. Repeated rewrites keep the delivery pending.
func TestWorkItemDoesNotSettleNormalizedPullRequestEdit(t *testing.T) {
	f := setup(t)
	f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	original := f.publishedPR()
	const summary = "Handle the empty input too."
	result := implementerResult(summary, deliveryRisk)
	id := f.endDelivery(implementer, result, controlplane.PushMoved)
	f.repo.normalizePullRequestTitle = true
	checkPending := func(edits int, delay time.Duration) {
		t.Helper()
		if after, err := f.reconcile(t.Context(), f.key); err != nil || after != delay {
			t.Fatalf("reconcile = (%v, %v), want a retry in %v", after, err, delay)
		}
		f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
		pr := f.repo.prs[0]
		if f.publishedPR() != original || pr.Title != strings.ToUpper(original.Title) || f.repo.prCreates != 1 || f.repo.prEdits != edits {
			t.Fatalf("normalized PR = %+v, published %+v, want original %+v with one create and %d edits (got %d and %d)",
				pr, f.publishedPR(), original, edits, f.repo.prCreates, f.repo.prEdits)
		}
	}
	for edits := 1; edits <= 2; edits++ {
		checkPending(edits, interval)
		// A write notification or another event can wake the controller immediately.
		checkPending(edits, interval)
		f.now = f.now.Add(interval / 2)
		restartPlanController(f)
		checkPending(edits, interval/2)
		if edits == 1 {
			f.now = f.now.Add(interval / 2)
		}
	}

	// A live match can settle the first attempt before its deadline. The next
	// delivery must be able to edit while that deadline is still in force.
	f.repo.prs[0].Title = original.Title
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	if f.repo.prEdits != 2 {
		t.Fatal("edited a PR whose live text already matched")
	}
	next := f.endDelivery(implementer, implementerResult("Handle whitespace too.", deliveryRisk), controlplane.PushMoved)
	f.pass()
	f.deliveryState(next, measures.StateEnded, measures.OutcomeDone)
	if f.repo.prEdits != 3 {
		t.Fatalf("new delivery made %d total edits, want 3", f.repo.prEdits)
	}
}

func TestWorkItemRejectsInvalidPullRequestTitle(t *testing.T) {
	for _, title := range []string{"", "   ", " " + deliveryTitle, deliveryTitle + " "} {
		t.Run(fmt.Sprintf("%q", title), func(t *testing.T) {
			f := setup(t)
			if title != "" {
				f.repo.prs = []github.PR{{Number: 42, State: "OPEN", Author: github.Actor{ID: botAccount}}}
			}
			result := strings.Replace(implementerResult(deliverySummary, deliveryRisk), fmt.Sprintf("%q", deliveryTitle), fmt.Sprintf("%q", title), 1)
			id := f.endDelivery(implementer, result, controlplane.PushMoved)
			f.pass()
			f.deliveryState(id, measures.StateSettled, measures.OutcomeFailed)
			if f.repo.prCreates != 0 || f.repo.prEdits != 0 || f.publishedPR() != (queue.Text{}) {
				t.Fatal("published an invalid title")
			}
		})
	}
}

func TestWorkItemRejectsUnsafeDeliveryText(t *testing.T) {
	for _, tc := range []struct {
		name, summary, risk string
	}{
		{"mention in summary", "Ask @user for an example.", deliveryRisk},
		{"comment opener in risk", deliverySummary, "An input contains <!--."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			id := f.endDelivery(implementer, implementerResult(tc.summary, tc.risk), controlplane.PushMoved)
			if tc.name == "comment opener in risk" {
				f.repo.prs = []github.PR{{Number: 42, State: "OPEN", Author: github.Actor{ID: botAccount}}}
			}
			f.pass()
			f.deliveryState(id, measures.StateSettled, measures.OutcomeFailed)
			if f.repo.prCreates != 0 || f.repo.prEdits != 0 || f.publishedPR() != (queue.Text{}) {
				t.Fatal("published rejected result text")
			}
		})
	}
}

func TestWorkItemRecoversPullRequestCreate(t *testing.T) {
	for _, tc := range []struct {
		name           string
		loseCheckpoint bool
	}{
		{"lost response", false},
		{"restart with intent only", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			restartPlanController(f)
			configurePriorityDisplay(f, strings.ReplaceAll(gateTargetWithPaths, "release/*", "trunk"))
			f.repo.changedPaths = github.ChangedPaths{Paths: []string{"nodes/disk.nix"}}
			id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
			if tc.loseCheckpoint {
				f.repo.afterCreatePullRequest = func() {
					row, err := f.store.Get(t.Context(), f.key)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := f.store.Write(t.Context(), f.key, controlplane.Change{
						ExpectedRevision: row.Revision,
						Phase:            row.Phase,
						Data:             row.Data,
						Step:             "concurrent change",
					}); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				f.repo.createPullRequestErr = context.DeadlineExceeded
			}
			delay, err := f.reconcile(t.Context(), f.key)
			if err != nil {
				t.Fatal(err)
			}
			_, item := f.phase(AtWork)
			open := item.Opens[id]
			if open.IntentAt.IsZero() || open.ObjectID != 0 || open.Unknown == tc.loseCheckpoint || f.publishedPR() != (queue.Text{}) {
				t.Fatalf("open = %+v, published = %+v", open, f.publishedPR())
			}
			f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
			if tc.loseCheckpoint {
				restartPlanController(f)
				delay, err = f.reconcile(t.Context(), f.key)
				if err != nil {
					t.Fatal(err)
				}
				_, item = f.phase(AtWork)
				open = item.Opens[id]
			}
			if delay != open.NextAt.Sub(f.now) || delay < 8*time.Second || delay > 10*time.Second {
				t.Fatalf("recovery delay = %v, next lookup at %v (now %v)", delay, open.NextAt, f.now)
			}
			// A wakeup before the lookup is due must retain the scheduled time.
			f.now = f.now.Add(delay / 2)
			restartPlanController(f)
			remaining, err := f.reconcile(t.Context(), f.key)
			if err != nil || remaining != open.NextAt.Sub(f.now) {
				t.Fatalf("early wakeup delay = %v, want %v (error %v)", remaining, open.NextAt.Sub(f.now), err)
			}
			if !slices.Equal(f.repo.writes, []string{"create"}) {
				t.Fatalf("writes before confirming creation = %v", f.repo.writes)
			}
			f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
			f.now = f.now.Add(remaining)
			f.pass()
			_, item = f.phase(AtWork)
			if f.repo.prCreates != 1 || f.repo.prEdits != 0 ||
				item.Opens[id].ObjectID != int64(f.repo.prs[0].Number) || f.publishedPR().PR != f.repo.prs[0].Number {
				t.Fatalf("did not recover existing PR: open %+v, published %+v, %d creates, %d edits",
					item.Opens[id], f.publishedPR(), f.repo.prCreates, f.repo.prEdits)
			}
			f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
			f.pass()
			if !slices.Equal(f.repo.writes, []string{"create", "label:vmtest", "label:priority/p1"}) {
				t.Fatalf("writes after recovering creation = %v", f.repo.writes)
			}
		})
	}
}

// Neither a POST response nor a lookup by marker proves the title and body.
// The control plane must restore the validated rendering before recording it.
func TestWorkItemConfirmsCreatedPullRequestText(t *testing.T) {
	for _, lostResponse := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost response %t", lostResponse), func(t *testing.T) {
			f := setup(t)
			restartPlanController(f)
			id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
			marker := issues.Marker(issues.ToolPrefix, "pull-request", "7/"+id)
			f.repo.afterCreatePullRequest = func() {
				f.repo.prs[0].Title = "Ask @someone"
				f.repo.prs[0].Body = "Closes #9\n\n" + marker
			}
			if lostResponse {
				f.repo.createPullRequestErr = context.DeadlineExceeded
			}
			f.pass()
			if lostResponse {
				f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
				if f.publishedPR() != (queue.Text{}) {
					t.Fatal("recorded text before recovering the create")
				}
				restartPlanController(f)
				f.now = f.now.Add(time.Minute)
				f.pass()
			}
			_, item := f.phase(AtWork)
			f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
			pr := f.repo.prs[0]
			want := queue.Text{PR: pr.Number, Title: deliveryTitle, Body: fmt.Sprintf("%s\n\nRisks:\n\n- %s\n\nRefs #7\n\n%s", deliverySummary, deliveryRisk, marker)}
			if item.Opens[id].ObjectID != int64(pr.Number) || f.publishedPR() != want || pr.Title != want.Title || pr.Body != want.Body ||
				f.repo.prCreates != 1 || f.repo.prEdits != 1 {
				t.Fatalf("confirmed create: published %+v, PR %+v, %d creates, %d edits", f.publishedPR(), pr, f.repo.prCreates, f.repo.prEdits)
			}
			restartPlanController(f)
			f.pass()
			if f.repo.prCreates != 1 || f.repo.prEdits != 1 || f.publishedPR() != want {
				t.Fatal("replayed repaired create")
			}
		})
	}
}

func TestWorkItemDoesNotSettleNormalizedPullRequestCreate(t *testing.T) {
	for _, lostResponse := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost response %t", lostResponse), func(t *testing.T) {
			f := setup(t)
			restartPlanController(f)
			id := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
			f.repo.normalizePullRequestTitle = true
			if lostResponse {
				f.repo.createPullRequestErr = context.DeadlineExceeded
				f.pass()
				restartPlanController(f)
				f.now = f.now.Add(time.Minute)
			}
			for edits := 1; edits <= 2; edits++ {
				if after, err := f.reconcile(t.Context(), f.key); err != nil || after != interval {
					t.Fatalf("reconcile = (%v, %v), want a retry in %v", after, err, interval)
				}
				_, item := f.phase(AtWork)
				f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
				pr := f.repo.prs[0]
				if item.Opens[id].ObjectID != int64(pr.Number) || f.publishedPR() != (queue.Text{}) || pr.Title != strings.ToUpper(deliveryTitle) ||
					f.repo.prCreates != 1 || f.repo.prEdits != edits {
					t.Fatalf("normalized create: published %+v, PR %+v, %d creates, %d edits", f.publishedPR(), pr, f.repo.prCreates, f.repo.prEdits)
				}
				if after, err := f.reconcile(t.Context(), f.key); err != nil || after != interval {
					t.Fatalf("early reconcile = (%v, %v), want a retry in %v", after, err, interval)
				}
				f.deliveryState(id, measures.StateEnded, measures.OutcomeDone)
				if f.repo.prEdits != edits || f.repo.prCreates != 1 || f.publishedPR() != (queue.Text{}) {
					t.Fatalf("early reconcile: published %+v, %d creates, %d edits", f.publishedPR(), f.repo.prCreates, f.repo.prEdits)
				}
				f.now = f.now.Add(interval)
			}
		})
	}
}

// The phase and publication must agree when GitHub reopens an older PR.
func TestWorkItemKeepsReopenedEarlierPullRequest(t *testing.T) {
	f := setup(t)
	f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	first := f.publishedPR()
	f.repo.prs[0].State = "CLOSED"
	f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	f.repo.prs[1].State = "CLOSED"
	f.repo.prs[0].State = "OPEN"
	id := f.endDelivery(implementer, implementerResult("Handle empty input.", deliveryRisk), controlplane.PushMoved)
	f.pass()
	f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
	if f.publishedPR().PR != first.PR || f.repo.prCreates != 2 || f.repo.prEdits != 1 {
		t.Fatalf("publication did not select reopened PR: %+v", f.publishedPR())
	}
	f.pass()
	f.phase(WaitChecks)
	f.noGrant()

	// The newer, closed PR is still listed while the reopened one is missing.
	f.repo.hideBranchPRNumber = first.PR
	restartPlanController(f)
	f.pass()
	f.phase(WaitChecks)
	f.noGrant()
}

func TestWorkItemOpensNewPullRequestAfterEarlierClose(t *testing.T) {
	f := setup(t)
	first := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	f.repo.prs[0].State = "CLOSED"
	closed := f.repo.prs[0]
	second := f.endDelivery(implementer, implementerResult(deliverySummary, deliveryRisk), controlplane.PushMoved)
	f.pass()
	f.deliveryState(second, measures.StateSettled, measures.OutcomeDone)
	if f.repo.prCreates != 2 || f.repo.prEdits != 0 || !reflect.DeepEqual(f.repo.prs[0], closed) {
		t.Fatalf("earlier PR changed, or new one was missing: %+v", f.repo.prs)
	}
	row, err := f.store.Get(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		t.Fatal(err)
	}
	newPR := f.repo.prs[1]
	key, ok := issues.MarkerKey(newPR.Body, issues.ToolPrefix, "pull-request")
	if !ok || key != "7/"+second || item.Opens[second].ObjectID != int64(newPR.Number) ||
		item.Opens[first].ObjectID != int64(closed.Number) || f.publishedPR().PR != newPR.Number {
		t.Fatalf("new PR key = %q, checkpoints = %+v, published = %+v", key, item.Opens, f.publishedPR())
	}
}
