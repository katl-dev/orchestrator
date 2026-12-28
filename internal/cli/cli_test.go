package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/internal/cli"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/grpc"
)

const (
	repository = "example/project"
	token      = "maintainer-token"
	runner     = "runner-token"
)

type fakeGitHub struct {
	comments map[int][]decisions.Comment
	labels   map[int][]string
}

func (g *fakeGitHub) Comments(_ context.Context, issue int) ([]decisions.Comment, error) {
	return g.comments[issue], nil
}

func (g *fakeGitHub) CreateComment(_ context.Context, issue int, body string) (int64, error) {
	id := int64(len(g.comments[issue]) + 1)
	g.comments[issue] = append(g.comments[issue], decisions.Comment{ID: id, Body: body})
	return id, nil
}

func (g *fakeGitHub) DeleteComment(_ context.Context, issue int, id int64) error {
	g.comments[issue] = slices.DeleteFunc(g.comments[issue], func(c decisions.Comment) bool { return c.ID == id })
	return nil
}

func (g *fakeGitHub) Labels(_ context.Context, issue int) ([]string, error) {
	return g.labels[issue], nil
}

func (*fakeGitHub) IssueTimeline(context.Context, int) ([]github.IssueEvent, error) {
	return nil, nil
}

func (g *fakeGitHub) EnsureLabel(_ context.Context, issue int, label string) error {
	if slices.ContainsFunc(g.labels[issue], func(current string) bool { return issues.SameLabel(current, label) }) {
		return nil
	}
	g.labels[issue] = append(g.labels[issue], label)
	return nil
}

type fakeAsker struct {
	sent string
}

func (a *fakeAsker) Send(_ context.Context, b decisions.Batch) error {
	a.sent = b.ID
	return nil
}

func (a *fakeAsker) Result(_ context.Context, batch decisions.Batch) (json.RawMessage, bool, error) {
	if batch.ID == "" || batch.ID != a.sent {
		return nil, false, errors.New("batch was not sent")
	}
	return json.RawMessage(`{"answers":[{"item":"1","answer":"maintainer","reason":"Requires external access."}]}`), true, nil
}

type fixture struct {
	t         *testing.T
	store     *controlplane.Store
	conn      *grpc.ClientConn
	github    *fakeGitHub
	decisions *decisions.Decisions
	now       time.Time
}

func setup(t *testing.T, opts ...grpc.DialOption) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seter.db")
	if _, err := controlplane.Init(t.Context(), path, repository, false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, repository)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	f := &fixture{
		t: t, store: store, now: time.Now(),
		github: &fakeGitHub{comments: make(map[int][]decisions.Comment), labels: make(map[int][]string)},
	}
	f.decisions, err = decisions.New(store, f.github, &fakeAsker{}, decisions.Config{
		Prefix: "kindling", Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}

	server, err := apiserver.NewServer(token, map[string]string{"laptop": runner}, func() (*controlplane.Store, error) {
		return store, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.conn = apitest.Connect(t, server, opts...)
	return f
}

func question(target int) decisions.Question {
	return decisions.Question{
		Target: target, Rule: "classify", Cause: "head", Kind: "classification",
		Text: "What should happen next?", Options: []string{"stop", "continue"},
		Default: "stop", Deadline: time.Hour,
	}
}

func (f *fixture) settle(q decisions.Question) decisions.Outcome {
	f.t.Helper()
	outcome, _, err := f.decisions.Settle(f.t.Context(), q)
	if err != nil {
		f.t.Fatal(err)
	}
	return outcome
}

func (f *fixture) run(credential string, wantCode int, args ...string) string {
	f.t.Helper()
	var out, stderr bytes.Buffer
	code := cli.New(f.conn, credential, &out, &stderr).Run(f.t.Context(), args)
	if code != wantCode {
		f.t.Fatalf("seter %v exited %d, want %d. stdout=%q stderr=%q", args, code, wantCode, out.String(), stderr.String())
	}
	if wantCode == 0 {
		return out.String()
	}
	return stderr.String()
}

func (f *fixture) decision(id string) *apiv1.Decision {
	f.t.Helper()
	ctx, cancel := apitransport.CallContext(f.t.Context(), token, false)
	defer cancel()
	record, err := apiv1.NewAPIClient(f.conn).GetDecision(ctx, &apiv1.GetDecisionRequest{Id: id})
	if err != nil {
		f.t.Fatal(err)
	}
	return record
}

func assertText(t *testing.T, got string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(got, part) {
			t.Errorf("output %q is missing %q", got, part)
		}
	}
}

func assertPost(t *testing.T, comment decisions.Comment, kind, key, text string) {
	t.Helper()
	assertText(t, comment.Body, text)
	if got, ok := issues.MarkerKey(comment.Body, "kindling", kind); !ok || got != key {
		t.Errorf("comment marker = %q, %t, want %q", got, ok, key)
	}
}

// A successful CLI command can persist an answer, but only Settle publishes it.
func TestDecide(t *testing.T) {
	f := setup(t)
	defaulted := question(19)
	defaulted.Urgent = true
	f.now = f.now.Add(-defaulted.Deadline)
	for range 3 {
		f.settle(defaulted)
	}
	f.now = f.now.Add(defaulted.Deadline)
	for range 3 {
		f.settle(defaulted)
	}
	if got := f.settle(defaulted).State; got != decisions.Defaulted {
		t.Fatalf("seeded decision = %q, want defaulted", got)
	}
	batch := controlplane.Key{Kind: controlplane.Decision, ID: "batch/19/classify/head#1"}
	if row, err := f.store.Get(t.Context(), batch); err != nil || row.Revision == 0 {
		t.Fatalf("seed batch = %+v, %v", row, err)
	}

	waiting := question(18)
	f.settle(waiting)
	f.settle(waiting)
	const id = "18/classify/head"
	views, err := decisions.ListDecisions(t.Context(), f.store)
	if err != nil || len(views) != 2 || views[0].ID != "19/classify/head" || views[1].ID != id {
		t.Fatalf("decision views = %v, %v, want the two questions in deadline order", views, err)
	}
	listed := f.run(token, 0, "decide")
	assertText(t, listed, id, "#18", "classify", "Deadline:", "Options: stop, continue", "Default: stop", waiting.Text)
	if strings.Contains(listed, "19/classify/head") || strings.Contains(listed, "batch/") {
		t.Errorf("decide listed a closed decision or batch: %q", listed)
	}
	assertText(t, f.run(token, 1, "decide", id, "maintainer"), "InvalidArgument")
	assertText(t, f.run(token, 1, "decide", "19/classify/head", "continue"), "FailedPrecondition")

	before := len(f.github.comments[18])
	assertText(t, f.run(token, 0, "decide", id, "continue"), "Answered "+id+" with continue.", "https://github.com/example/project/issues/18")
	record := f.decision(id)
	if record.GetPhase() != "answering" || record.GetAnswer() != "continue" || record.GetAnsweredBy() != "maintainer" {
		t.Fatalf("stored decision after CLI answer = %v", record)
	}
	if got := len(f.github.comments[18]); got != before {
		t.Fatalf("API created a GitHub comment: %v", f.github.comments[18][before:])
	}

	f.settle(waiting)
	want := decisions.Outcome{State: decisions.Answered, Choice: "continue"}
	if got := f.settle(waiting); got != want {
		t.Errorf("settled outcome = %+v, want %+v", got, want)
	}
	f.run(token, 0, "decide", id, "continue")
	f.settle(waiting)
	comments := f.github.comments[18][before:]
	if len(comments) != 1 {
		t.Fatalf("answer and replay created %d comments, want one", len(comments))
	}
	assertPost(t, comments[0], "decision-answer", id+"/maintainer", "The maintainer answered `continue`.")
}

// A stale waiting phase must not let a late answer displace the default.
func TestDecideRejectsExpiredUnsettledQuestion(t *testing.T) {
	f := setup(t)
	q := question(18)
	f.now = f.now.Add(-2 * q.Deadline)
	f.settle(q)
	f.settle(q)

	const id = "18/classify/head"
	if got := f.decision(id); got.GetPhase() != "waiting" || got.GetAnswerable() {
		t.Fatalf("decision after the deadline = %v, want waiting and unanswerable", got)
	}
	if shown := f.run(token, 0, "decide"); strings.Contains(shown, id) {
		t.Errorf("decide listed an expired question: %q", shown)
	}
	assertText(t, f.run(token, 1, "decide", id, "continue"), "FailedPrecondition")
	if got := f.decision(id); got.GetPhase() != "waiting" || got.GetAnswer() != "" {
		t.Fatalf("late answer changed the decision: %v", got)
	}

	f.now = f.now.Add(2 * q.Deadline)
	f.settle(q)
	f.settle(q)
	if got := f.settle(q); got != (decisions.Outcome{State: decisions.Defaulted, Choice: q.Default}) {
		t.Errorf("settlement after deadline = %+v, want the default %q", got, q.Default)
	}
}

// An Approval exposes evidence while GitHub label removal remains its answer.
func TestApproveShowsEvidence(t *testing.T) {
	f := setup(t)
	r := decisions.ApprovalRequest{
		Action: decisions.ActionMergeProtectedSection, Number: 41, Head: "abc123",
		Requester: "merge controller", Quote: "Changed the goal.\n\x1b[2JNew line.",
	}
	for range 3 {
		if _, _, err := f.decisions.Approve(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	const id = "41/merge-protected-section/abc123"
	const link = "https://github.com/example/project/issues/41"
	shown := f.run(token, 0, "approve", id)
	assertText(t, shown, "Authorises: merging head abc123 of #41", "Requested by: merge controller",
		"Evidence:\n    Changed the goal.\n    �[2JNew line.", "Answer on: "+link)
	if strings.ContainsRune(shown, '\x1b') {
		t.Errorf("approval evidence printed an ESC byte: %q", shown)
	}
	assertText(t, shown, "names each action-needed label to remove to approve")

	key := controlplane.Key{Kind: controlplane.Approval, ID: id}
	before, err := f.store.Get(t.Context(), key)
	if err != nil || before.Phase != "open" {
		t.Fatalf("approval before the CLI choice = %+v, %v", before, err)
	}
	assertText(t, f.run(token, 1, "approve", id, "x"), "offers no choice", link)
	after, err := f.store.Get(t.Context(), key)
	if err != nil || after.Revision != before.Revision || !slices.Equal(f.github.labels[41], []string{"kindling/action-needed"}) {
		t.Errorf("CLI choice changed Approval: revision %d -> %d, labels %v, error %v",
			before.Revision, after.Revision, f.github.labels[41], err)
	}

	// Simulate the maintainer granting this head, then a new head requesting approval.
	delete(f.github.labels, r.Number)
	if state, _, err := f.decisions.Approve(t.Context(), r); err != nil || state != decisions.Granted {
		t.Fatalf("grant original head = %s, %v", state, err)
	}
	r.Head, r.Quote = "def456", "Different change."
	for range 3 {
		if _, _, err := f.decisions.Approve(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}

	old := f.run(token, 0, "approve", id)
	assertText(t, old, "abc123", "Changed the goal.", link)
	oldChoice := f.run(token, 1, "approve", id, "x")
	assertText(t, oldChoice, "granted", link)
	for _, output := range []string{old, oldChoice} {
		if strings.Contains(output, "action-needed") {
			t.Errorf("granted Approval printed label instructions: %q", output)
		}
	}
	assertText(t, f.run(token, 0, "approve", "41/merge-protected-section/def456"), "Different change.", "names each action-needed label to remove")
}

// Recording a choice is durable, and a later pass publishes it exactly once.
func TestApproveRecordsEscalationChoice(t *testing.T) {
	f := setup(t)
	q := question(42)
	q.Urgent = true
	q.Escalation = decisions.EscalationAccess
	for range 10 {
		f.settle(q)
	}
	want := decisions.Outcome{State: decisions.Escalated, Choice: "maintainer"}
	if got := f.settle(q); got != want {
		t.Fatalf("seeded escalation = %+v, want %+v", got, want)
	}

	const id = "42/classify/head"
	const link = "https://github.com/example/project/issues/42"
	assertText(t, f.run(token, 0, "approve"), id, q.Text, "Reason: Requires external access.")
	before := len(f.github.comments[42])
	assertText(t, f.run(token, 1, "approve", id, "unoffered"), "InvalidArgument")
	if got := f.decision(id).GetChoice(); got != "" {
		t.Fatalf("rejected option was recorded as %q", got)
	}
	assertText(t, f.run(token, 0, "approve", id, "stop"), "Recorded stop for "+id, link)
	if got := f.decision(id).GetChoice(); got != "stop" {
		t.Fatalf("stored choice = %q, want stop", got)
	}
	if got := len(f.github.comments[42]); got != before {
		t.Fatalf("API created a GitHub comment: %v", f.github.comments[42][before:])
	}
	if got := f.settle(q); got != want {
		t.Errorf("recording the choice changed the outcome to %+v, want %+v", got, want)
	}
	f.run(token, 0, "approve", id, "stop")
	assertText(t, f.run(token, 1, "approve", id, "continue"), "FailedPrecondition")
	f.settle(q)
	comments := f.github.comments[42][before:]
	if len(comments) != 1 {
		t.Fatalf("choice and replay created %d comments, want one", len(comments))
	}
	assertPost(t, comments[0], "decision-choice", id, "The maintainer chose `stop`.")
	if !slices.Equal(f.github.labels[42], []string{"kindling/action-needed"}) {
		t.Errorf("CLI choice changed labels: %v", f.github.labels[42])
	}
}

// A CLI request must use the maintainer credential, even for log reads.
func TestMaintainerVerbsRequireMaintainerToken(t *testing.T) {
	f := setup(t)
	for _, args := range [][]string{{"decide"}, {"approve"}, {"logs", "attempt-id"}} {
		t.Run(args[0], func(t *testing.T) {
			assertText(t, f.run(runner, 1, args...), "PermissionDenied")
			assertText(t, f.run("", 1, args...), "Unauthenticated")
		})
	}
}

// A regressing cursor repeats events, and a terminal-state check can miss a
// settlement that committed after the previous page was fetched.
func TestLogsPollsAttemptEvents(t *testing.T) {
	polled := make(chan struct{})
	resume := make(chan struct{})
	polls := 0
	f := setup(t, grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any,
		conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption,
	) error {
		err := invoke(ctx, method, req, reply, conn, opts...)
		if err != nil || method != apiv1.API_ListEvents_FullMethodName {
			return err
		}
		polls++
		if polls <= 2 {
			select {
			case polled <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-resume:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	attempt, err := f.store.GrantAttempt(ctx, controlplane.Grant{WorkItem: "one", Role: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.store.GrantAttempt(ctx, controlplane.Grant{WorkItem: "two", Role: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	if expired, err := f.store.ExpireAttempt(ctx, other.ID); err != nil || !expired {
		t.Fatalf("expire another attempt = %t, %v", expired, err)
	}

	var out, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.New(f.conn, token, &out, &stderr).Run(ctx, []string{"logs", "--interval", "10ms", attempt.ID})
	}()
	waitForPage := func() {
		t.Helper()
		select {
		case <-polled:
		case code := <-done:
			t.Fatalf("logs exited %d before the next poll: %s", code, stderr.String())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	releasePage := func() {
		t.Helper()
		select {
		case resume <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}

	waitForPage()
	if _, apply, err := f.store.EndAttempt(ctx, attempt.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
		t.Fatalf("end attempt = apply %t, %v", apply, err)
	}
	releasePage()
	waitForPage()
	if settled, err := f.store.SettleApplied(ctx, attempt.ID); err != nil || !settled {
		t.Fatalf("settle attempt = %t, %v", settled, err)
	}
	releasePage()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("logs exited %d: %s", code, stderr.String())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var transitions []string
	for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		stamp, transition, _ := strings.Cut(line, " ")
		if _, err := time.Parse(time.RFC3339, stamp); err != nil {
			t.Fatalf("event timestamp %q: %v", stamp, err)
		}
		transitions = append(transitions, transition)
	}
	want := []string{" -> open granted", "open -> ended result", "ended -> settled applied"}
	if !slices.Equal(transitions, want) {
		t.Errorf("logs transitions = %q, want %q", transitions, want)
	}
}

func (g *fakeGitHub) OpenPullRequest(context.Context, int) (int, error) { return 0, nil }
