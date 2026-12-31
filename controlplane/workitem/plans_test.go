package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

func reportPlan(f *fixture, grant controlplane.LeaseGrant, text string) {
	f.t.Helper()
	f.uploadPlan(grant, text)
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: harnessResult(f.t, planResult)})
}

func restartPlanController(f *fixture) {
	f.reconciler = newReconciler(f.store, f.newLeases(), f.budget, f.repo, f.repo, fakeMaterial(true), nil)
	f.reconciler.now = func() time.Time { return f.now }
}

// Sharing one comment across planner rounds would overwrite the earlier plan.
func TestWorkItemPostsEachPlanOnce(t *testing.T) {
	f := setup(t)
	f.pass()
	first := f.grant(planner, 1)
	reportPlan(f, first, planText)
	f.pass()
	if len(f.repo.comments) != 1 {
		t.Fatalf("posted %d comments on settlement, want 1", len(f.repo.comments))
	}
	firstComment := f.repo.comments[0]
	assertPlanComment(t, firstComment, first, planText)

	// Start a second planner round directly. Replan policy is independent
	// of settling and posting the planner's result.
	second, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
		Runner:   "worker",
		Grace:    time.Hour,
		WorkItem: f.key.ID,
		Role:     planner,
	})
	if err != nil {
		t.Fatal(err)
	}
	const replanText = "## Revise the parser\n\nAvoid @someone, fixes #123 and <!-- injected -->."
	replan := controlplane.LeaseGrant{ID: second.ID, Generation: second.Generation}
	reportPlan(f, replan, replanText)
	f.pass()
	if len(f.repo.comments) != 2 || f.repo.comments[0] != firstComment || f.repo.comments[1].ID == firstComment.ID {
		t.Fatalf("comments after the second plan = %+v, want two with the first unchanged", f.repo.comments)
	}
	assertPlanComment(t, f.repo.comments[1], replan, "## Revise the parser\n\nAvoid @\u200bsomeone, fixes \u200b#123 and &lt;!-- injected -->.")

	// Replay the controller and isolate comment calls from its normal issue reads.
	restartPlanController(f)
	f.pass()
	f.pass()
	if f.repo.creates != 2 || f.repo.commentReads != 0 || f.repo.appIDReads != 0 || f.repo.deletes != 0 {
		t.Fatalf("plan calls = %d creates, %d reads, %d ID reads, %d deletes", f.repo.creates, f.repo.commentReads, f.repo.appIDReads, f.repo.deletes)
	}
}

func assertPlanComment(t *testing.T, comment github.Comment, grant controlplane.LeaseGrant, text string) {
	t.Helper()
	key := fmt.Sprintf("%d/%s", issueNumber, grant.ID)
	want := fmt.Sprintf("**Plan** from generation %d\n\n%s\n\n%s", grant.Generation, text, issues.Marker(issues.ToolPrefix, "plan", key))
	if comment.Body != want || comment.Author.ID != botAccount {
		t.Fatalf("comment = %+v, want App-authored body %q", comment, want)
	}
}

// Reject pausing settlement with publication, or dropping the held plan.
func TestWorkItemDefersPlanCommentDuringHold(t *testing.T) {
	for _, source := range []string{"issue label", "recorded hold"} {
		t.Run(source, func(t *testing.T) {
			f := setup(t)
			f.pass()
			grant := f.grant(planner, 1)
			var release func()
			if source == "issue label" {
				f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
				release = func() { delete(f.repo.liveLabels, issues.ActionNeededLabel) }
			} else {
				release = f.recordSpendHold()
			}
			reportPlan(f, grant, planText)
			f.pass()
			f.pass()
			_, item := f.phase(WaitMaintainer)
			if len(item.Plans) != 1 || item.Plans[0].Attempt != grant.ID || item.Plans[0].Text != planText {
				t.Fatalf("plans while held = %+v, want the completed plan", item.Plans)
			}
			if attempt := f.requireAttempts(1)[0]; attempt.State != measures.StateSettled {
				t.Fatalf("attempt state = %s, want settled", attempt.State)
			}
			if f.repo.creates != 0 || f.repo.patches != 0 || f.repo.commentReads != 0 || f.repo.deletes != 0 {
				t.Fatalf("plan calls while held = %d creates, %d patches, %d reads, %d deletes", f.repo.creates, f.repo.patches, f.repo.commentReads, f.repo.deletes)
			}
			release()
			f.pass()
			f.pass()
			if f.repo.creates != 1 || len(f.repo.comments) != 1 {
				t.Fatalf("published %d plans in %d creates after release, want one", len(f.repo.comments), f.repo.creates)
			}
			assertPlanComment(t, f.repo.comments[0], grant, planText)
		})
	}
}

// Returning a post refusal inside the phase step would withdraw the implementer.
func TestWorkItemDispatchesWhilePlanPostIsRefused(t *testing.T) {
	f := setup(t)
	restartPlanController(f)
	f.pass()
	grant := f.grant(planner, 1)
	reportPlan(f, grant, planText)
	refusal := &github.StatusError{Status: http.StatusUnprocessableEntity}
	f.repo.createCommentErr = refusal
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, refusal) {
		t.Fatalf("reconcile error = %v, want refusal", err)
	}
	f.now = f.now.Add(interval)
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, refusal) {
		t.Fatalf("dispatch reconcile error = %v, want refusal", err)
	}
	author := f.grant(implementer, 2)
	if len(f.repo.comments) != 0 || !strings.Contains(author.Brief, "## Plan\n\n"+planText) {
		t.Fatalf("posted %d comments, implementer brief = %q", len(f.repo.comments), author.Brief)
	}
	f.pass()
	if f.repo.creates != 2 {
		t.Fatalf("the refusal's store wakeup immediately retried the create: %d calls", f.repo.creates)
	}
}

// Retrying a refused intent or filling in a legacy plan must not post on a done item.
func TestWorkItemDoesNotPostPlansWhenDone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		legacy bool
	}{
		{name: "pending post reaches done"},
		{name: "legacy record", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			restartPlanController(f)
			f.pass()
			grant := f.grant(planner, 1)
			refusal := &github.StatusError{Status: http.StatusUnprocessableEntity}
			f.repo.createCommentErr = refusal
			reportPlan(f, grant, planText)
			if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, refusal) {
				t.Fatalf("reconcile error = %v, want refusal", err)
			}

			f.repo.state = "CLOSED"
			f.pass()
			row, item := f.phase(Done)
			if len(item.Plans) != 1 {
				t.Fatalf("stored %d plans, want 1", len(item.Plans))
			}
			plan := &item.Plans[0]
			if plan.Attempt != grant.ID || plan.Post.IntentAt.IsZero() || !plan.Post.Refused || plan.Post.ObjectID != 0 {
				t.Fatalf("stored plan = %+v, want a refused post", plan)
			}
			if tc.legacy {
				plan.Attempt = ""
				plan.Post = github.KeyedCreate{}
				data, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.Write(t.Context(), f.key, controlplane.Change{
					ExpectedRevision: row.Revision,
					Phase:            row.Phase,
					Data:             data,
				}); err != nil {
					t.Fatal(err)
				}
			}

			f.repo.createCommentErr = nil
			creates := f.repo.creates
			f.now = f.now.Add(2 * interval)
			restartPlanController(f)
			f.pass()
			f.pass()
			_, item = f.phase(Done)
			if f.repo.creates != creates || len(f.repo.comments) != 0 {
				t.Fatalf("done item made %d new creates and has %d comments", f.repo.creates-creates, len(f.repo.comments))
			}
			if len(item.Plans) != 1 || item.Plans[0].Post.ObjectID != 0 {
				t.Fatalf("stored plans = %+v, want one unposted plan", item.Plans)
			}
		})
	}
}

// Both a lost response and a lost checkpoint leave an already-created comment
// to find. A second POST on either path would create a duplicate.
func TestWorkItemRecoversPlanComment(t *testing.T) {
	for _, intentOnly := range []bool{false, true} {
		name := "lost response"
		if intentOnly {
			name = "restart with intent only"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			restartPlanController(f)
			f.pass()
			grant := f.grant(planner, 1)
			reportPlan(f, grant, planText)
			if intentOnly {
				f.repo.afterCreateComment = func() {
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
				f.repo.createCommentErr = context.DeadlineExceeded
				f.repo.landCommentOnError = true
			}
			f.pass()
			_, item := f.phase(AtWork)
			post := item.Plans[0].Post
			if post.IntentAt.IsZero() || post.ObjectID != 0 || post.Unknown != !intentOnly || len(f.repo.comments) != 1 {
				t.Fatalf("post after create = %+v with %d comments", post, len(f.repo.comments))
			}
			if intentOnly {
				restartPlanController(f)
				f.pass()
			}
			f.now = f.now.Add(time.Minute)
			f.pass()
			_, item = f.phase(ToImplement)
			if len(f.repo.comments) != 1 || f.repo.creates != 1 || f.repo.commentReads != 1 ||
				item.Plans[0].Post.ObjectID != f.repo.comments[0].ID {
				t.Fatalf("recovery = %+v with %d comments, %d creates and %d lookups",
					item.Plans[0].Post, len(f.repo.comments), f.repo.creates, f.repo.commentReads)
			}
			assertPlanComment(t, f.repo.comments[0], grant, planText)
			idReads := f.repo.appIDReads
			restartPlanController(f)
			f.pass()
			if f.repo.creates != 1 || f.repo.commentReads != 1 || f.repo.appIDReads != idReads || f.repo.deletes != 0 {
				t.Fatalf("settled recovery made further comment calls")
			}
		})
	}
}

// A forged marker cannot settle a pending write. The App still posts its own.
func TestWorkItemIgnoresForgedPlanComment(t *testing.T) {
	f := setup(t)
	restartPlanController(f)
	f.pass()
	grant := f.grant(planner, 1)
	reportPlan(f, grant, planText)
	f.repo.comments = []github.Comment{{
		ID:     1,
		Author: github.Actor{ID: botAccount + 1},
		Body:   issues.Marker(issues.ToolPrefix, "plan", fmt.Sprintf("%d/%s", issueNumber, grant.ID)),
	}}
	f.repo.createCommentErr = context.DeadlineExceeded
	f.pass()
	f.repo.createCommentErr = nil
	for range 5 {
		f.now = f.now.Add(5 * time.Minute)
		f.pass()
	}
	_, item := f.phase(ToImplement)
	if len(f.repo.comments) != 2 || f.repo.creates != 2 || item.Plans[0].Post.ObjectID != f.repo.comments[1].ID {
		t.Fatalf("forged marker recovery = %+v with %d comments and %d creates",
			item.Plans[0].Post, len(f.repo.comments), f.repo.creates)
	}
	assertPlanComment(t, f.repo.comments[1], grant, planText)

	// A late App comment is a stray after a repeated create. The watch
	// retires it and leaves the checkpoint and the other account's comment.
	checkpoint := f.repo.comments[1]
	stray := checkpoint
	stray.ID = 2
	f.repo.comments = append(f.repo.comments, stray)
	restartPlanController(f)
	f.now = f.now.Add(5 * time.Minute)
	f.pass()
	if len(f.repo.comments) != 2 || f.repo.comments[1] != checkpoint || f.repo.deletes != 1 {
		t.Fatalf("watch left %d comments and made %d deletes, want checkpoint and other account's comment",
			len(f.repo.comments), f.repo.deletes)
	}
}

// Cutting a byte slice directly can split a rune or leave no room for the marker.
func TestRenderPlanCommentTruncatesAtRuneBoundary(t *testing.T) {
	for _, prefix := range []string{"", "x"} {
		plan := Plan{Generation: 1, Text: prefix + strings.Repeat("🦀", github.TextLimit/2)}
		got := renderPlanComment(plan, "7/planner-id")
		key, ok := issues.MarkerKey(got, issues.ToolPrefix, "plan")
		if !utf8.ValidString(got) || len(got) > github.TextLimit || !ok || key != "7/planner-id" ||
			!strings.Contains(got, "The plan was truncated. The store holds the full text.") {
			t.Fatalf("truncated plan rendered %d bytes with marker %q (valid marker: %t)", len(got), key, ok)
		}
	}
}
