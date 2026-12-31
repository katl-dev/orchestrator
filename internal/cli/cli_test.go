package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/apitransport/apitest"
	"github.com/katl-dev/orchestrator/internal/cli"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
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
	pacing    *budget.Budget
	exporter  *measures.Exporter
	anchor    time.Time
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
		t:      t,
		store:  store,
		now:    time.Now(),
		github: &fakeGitHub{comments: make(map[int][]decisions.Comment), labels: make(map[int][]string)},
	}
	f.decisions, err = decisions.New(store, f.github, &fakeAsker{}, decisions.Config{
		Prefix: "kindling",
		Now:    func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}

	f.anchor = f.now.UTC().Truncate(time.Hour).Add(-time.Hour)
	f.pacing, err = budget.New(store, &agent.Config{Pools: map[string]agent.Pool{
		"fixture-pool": {
			Harness: "fixture",
			Limits: []agent.Limit{
				{Window: "weekly", Length: 7 * 24 * time.Hour, Anchor: f.anchor, Target: 90, Paced: true, Dollars: 100},
				{Window: "session", Scope: "Model", Models: []string{"model"}, Length: 5 * time.Hour, Anchor: f.anchor, Target: 90},
				{Window: "other", Length: 24 * time.Hour, Anchor: f.anchor, Target: 90, Paced: true},
			},
		},
	}}, nil, budget.Config{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.exporter = measures.NewExporter()
	server, err := apiserver.NewServer(token, map[string]string{"laptop": runner}, func() (*controlplane.Store, error) {
		return store, nil
	}, nil, apiserver.WithBudget(func() *budget.Budget { return f.pacing }), apiserver.WithMeasures(f.exporter))
	if err != nil {
		t.Fatal(err)
	}
	f.conn = apitest.Connect(t, server, opts...)
	return f
}

func question(target int) decisions.Question {
	return decisions.Question{
		Target:   target,
		Rule:     "classify",
		Cause:    "head",
		Kind:     "classification",
		Text:     "What should happen next?",
		Options:  []string{"stop", "continue"},
		Default:  "stop",
		Deadline: time.Hour,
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
		Action:    decisions.ActionMergeProtectedSection,
		Number:    41,
		Head:      "abc123",
		Requester: "merge controller",
		Quote:     "Changed the goal.\n\x1b[2JNew line.",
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

// A CLI request must use the maintainer credential, including for reads.
func TestMaintainerVerbsRequireMaintainerToken(t *testing.T) {
	f := setup(t)
	for _, args := range [][]string{{"decide"}, {"approve"}, {"logs", "attempt-id"}, {"status"}, {"budget"}} {
		t.Run(args[0], func(t *testing.T) {
			assertText(t, f.run(runner, 1, args...), "PermissionDenied")
			assertText(t, f.run("", 1, args...), "Unauthenticated")
		})
	}
}

func (f *fixture) seedWorkItem(issue int, phase string) {
	f.t.Helper()
	if _, err := f.store.Write(f.t.Context(), controlplane.IssueKey(issue), controlplane.Change{
		Phase: phase,
		Cause: "seed WorkItem",
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) seedRelease(phase release.Phase, issue int64, plan []int) {
	f.t.Helper()
	record := release.Record{Key: "4-0", Milestone: 4, Issue: github.KeyedCreate{ObjectID: issue}, Plan: plan}
	data, err := json.Marshal(record)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.Write(f.t.Context(), controlplane.Key{Kind: controlplane.Release, ID: record.Key}, controlplane.Change{
		Phase: string(phase),
		Data:  data,
		Cause: "seed release",
	}); err != nil {
		f.t.Fatal(err)
	}
}

// Status must use the stored phases of both resources and omit done WorkItems.
func TestStatusShowsWorkItemsAndRelease(t *testing.T) {
	f := setup(t)
	f.seedWorkItem(9, "to-plan")
	f.seedWorkItem(10, controlplane.WorkItemDone)
	f.seedWorkItem(100, "to-implement")
	f.seedRelease(release.Working, 42, []int{9, 100})

	output := f.run(token, 0, "status")
	assertText(t, output, "Release 4-0 (working)", "Milestone #4", "Issue #42 https://github.com/example/project/issues/42",
		"Plan #9 #100", "#9 to-plan https://github.com/example/project/issues/9\n",
		"#100 to-implement https://github.com/example/project/issues/100\n")
	if strings.Contains(output, "/issues/10\n") || !strings.HasPrefix(output, "Release ") {
		t.Fatalf("status should show the release first and omit the done issue, got %q", output)
	}
}

const statusTarget = `[commands]
check = ["check"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[work]
concurrent = `

// Reject substituting issue-number order or using the size of the ready
// order as the count of WorkItems in flight.
func TestStatusShowsPublishedWorkOrder(t *testing.T) {
	f := setup(t)
	if err := f.store.RecordTarget([]byte(statusTarget+"1\n"), "config"); err != nil {
		t.Fatal(err)
	}
	f.seedRelease(release.Working, 42, []int{7, 3})
	f.seedWorkItem(7, "to-plan")
	f.seedWorkItem(10, controlplane.WorkItemDone)
	f.seedWorkItem(11, controlplane.WorkItemWaitMaintainer)
	order := controlplane.WorkOrder(controlplane.OrderInput{
		Open: []controlplane.OrderIssue{
			{Number: 3, Ready: true},
			{Number: 7, Ready: true},
			{Number: 9, Ready: true, Priority: 1},
		},
		TopPriority: 1,
		Milestone:   map[int]bool{7: true, 3: true},
		Plan:        []int{7, 3},
	})
	if !f.store.PublishWorkOrder(f.store.DependencyGraphGeneration(), order) {
		t.Fatal("could not publish work order")
	}

	output := f.run(token, 0, "status")
	want := "WorkItems in flight: 2 of 1 (work.concurrent)\n" +
		"Work order:\n" +
		"1. #9 https://github.com/example/project/issues/9 (ahead of next by top priority)\n" +
		"2. #7 https://github.com/example/project/issues/7 (ahead of next by release in work)\n" +
		"3. #3 https://github.com/example/project/issues/3\n"
	if !strings.HasSuffix(output, want) {
		t.Errorf("status = %q, want suffix %q", output, want)
	}
}

// Reject treating an absent order as a published empty one or treating a
// configured zero as a missing limit.
func TestStatusDistinguishesUnavailableAndEmptyWorkOrder(t *testing.T) {
	f := setup(t)
	output := f.run(token, 0, "status")
	assertText(t, output, "WorkItems in flight: 0\n", "Work order is not available yet.")
	if strings.Contains(output, "No work is ready.") {
		t.Fatalf("status reported a ready-work count before Scope ran: %q", output)
	}

	if err := f.store.RecordTarget([]byte(statusTarget+"0\n"), "config"); err != nil {
		t.Fatal(err)
	}
	output = f.run(token, 0, "status")
	assertText(t, output, "WorkItems in flight: 0 of 0 (work.concurrent)", "Work order is not available yet.")
	if strings.Contains(output, "No work is ready.") {
		t.Fatalf("status reported an empty order before Scope ran: %q", output)
	}
	if !f.store.PublishWorkOrder(f.store.DependencyGraphGeneration(), controlplane.WorkOrder(controlplane.OrderInput{})) {
		t.Fatal("could not publish empty work order")
	}
	output = f.run(token, 0, "status")
	assertText(t, output, "WorkItems in flight: 0 of 0 (work.concurrent)", "No work is ready.")
	if strings.Contains(output, "Work order is not available yet.") {
		t.Fatalf("status reported the published empty order as unavailable: %q", output)
	}
}

// Reject narrowing a valid target count at the API boundary.
func TestStatusPreservesLargeWorkLimit(t *testing.T) {
	if strconv.IntSize == 32 {
		t.Skip("the target configuration uses a native int")
	}
	f := setup(t)
	if err := f.store.RecordTarget([]byte(statusTarget+"2147483648\n"), "config"); err != nil {
		t.Fatal(err)
	}
	assertText(t, f.run(token, 0, "status"), "WorkItems in flight: 0 of 2147483648 (work.concurrent)")
}

// A single page, textual ordering, or an early return with no release loses work.
func TestStatusReadsEveryPageWithoutARelease(t *testing.T) {
	f := setup(t)
	for issue := range 501 {
		f.seedWorkItem(issue+1, "to-plan")
	}
	output := f.run(token, 0, "status")
	assertText(t, output, "No release has opened.", "WorkItems in flight: 501\n")
	var items []string
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, "#") {
			items = append(items, line)
		}
	}
	if len(items) != 501 {
		t.Fatalf("status showed %d WorkItems, want 501", len(items))
	}
	for i, line := range items {
		want := fmt.Sprintf("#%d to-plan https://github.com/example/project/issues/%d", i+1, i+1)
		if line != want {
			t.Fatalf("status WorkItem line %d = %q, want %q", i+1, line, want)
		}
	}
}

// A release in opening has no link, and an empty plan still records a decision.
func TestStatusDistinguishesMissingReleaseDetails(t *testing.T) {
	for _, tc := range []struct {
		phase release.Phase
		issue int64
		plan  []int
		want  string
	}{
		{phase: release.Opening, want: "Release issue has not opened yet."},
		{phase: release.Planning, issue: 42, want: "Plan has not been recorded yet."},
		{phase: release.Working, issue: 42, plan: []int{}, want: "Plan is empty."},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			f := setup(t)
			f.seedRelease(tc.phase, tc.issue, tc.plan)
			output := f.run(token, 0, "status")
			assertText(t, output, "Release 4-0 ("+string(tc.phase)+")", tc.want, "No WorkItems in work.")
			if tc.issue == 0 && (strings.Contains(output, "#0") || strings.Contains(output, "/issues/0")) {
				t.Fatalf("opening release printed an issue link or number: %q", output)
			}
		})
	}
}

// Printing the release or the first page immediately would leave partial output.
func TestStatusReportsPageFailureWithoutPartialOutput(t *testing.T) {
	f := setup(t, grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any,
		conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption,
	) error {
		if query, ok := req.(*apiv1.ListWorkItemsRequest); ok && query.GetAfter() != 0 {
			return status.Error(codes.Unavailable, "test page failure")
		}
		return invoke(ctx, method, req, reply, conn, opts...)
	}))
	f.seedWorkItem(9, "to-plan")
	f.seedRelease(release.Working, 42, []int{9})
	var out, stderr bytes.Buffer
	code := cli.New(f.conn, token, &out, &stderr).Run(t.Context(), []string{"status"})
	if code != 1 || out.Len() != 0 {
		t.Fatalf("status exited %d with stdout %q, want 1 and no stdout", code, out.String())
	}
	assertText(t, stderr.String(), "Unavailable", "test page failure")
}

func TestStatusRejectsArguments(t *testing.T) {
	f := setup(t)
	assertText(t, f.run(token, 2, "status", "extra"), "Usage: seter status")
}

// The CLI must distinguish an anchor reset from a reading and an unknown
// share from a real zero. Its dollars must come from the metrics computation.
func TestBudgetShowsPacingAndWindowedSpend(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	reset := f.anchor.Add(4 * time.Hour)
	if err := f.pacing.RecordReading(ctx, "fixture-pool", f.now, agent.PlanUsage{Limits: []agent.LimitRow{
		{Window: agent.WindowSession, Scope: "Model", Used: 0, ResetsAt: reset},
	}}); err != nil {
		t.Fatal(err)
	}
	attempt, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: "one",
		Role:     "planner",
		Profile:  "fixture/model/high",
		Rates:    map[string]agent.Price{"model": {Input: 2.50}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, apply, err := f.store.EndAttempt(ctx, attempt.ID, controlplane.AttemptResult{
		Outcome:       measures.OutcomeDone,
		Usage:         map[string]agent.Tokens{"model": {Input: 500_000}},
		UsageSequence: 1,
		UsageFinal:    true,
	}); err != nil || !apply {
		t.Fatalf("end attempt = %t, %v, want applied result", apply, err)
	}
	if settled, err := f.store.SettleApplied(ctx, attempt.ID); err != nil || !settled {
		t.Fatalf("settle attempt = %t, %v, want settlement", settled, err)
	}
	f.now = f.anchor.Add(3 * time.Hour)
	if _, err := f.pacing.Pass(ctx); err != nil {
		t.Fatal(err)
	}

	loop, err := controlplane.NewMeasuresLoop(f.store, f.exporter, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop.Run(readCtx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	for {
		if _, ready := f.exporter.Windowed(); ready {
			break
		}
		select {
		case <-readCtx.Done():
			t.Fatal("measures loop did not publish figures")
		case <-time.After(10 * time.Millisecond):
		}
	}

	output := f.run(token, 0, "budget")
	assertText(t, output,
		"Fleet level 0 (normal pacing)\nPool fixture-pool\n",
		"weekly: on pace, 1.25% used, -0.36 pp lead, resets "+f.anchor.Add(7*24*time.Hour).Format(time.RFC3339)+" (configured anchor)\n",
		"session (Model): on pace, 0.00% used, resets "+reset.Format(time.RFC3339)+", uncalibrated\n",
		"other: on pace, resets "+f.anchor.Add(24*time.Hour).Format(time.RFC3339)+" (configured anchor), uncalibrated\n",
		"inexact_attempts figure=\"spend_dollars\" none\n",
	)
	recorder := httptest.NewRecorder()
	f.exporter.Handler().ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("metrics scrape = %d: %s", recorder.Code, recorder.Body)
	}
	for _, window := range []string{"7d", "28d"} {
		series := fmt.Sprintf("katl_orchestrator_spend_dollars{class=\"useful\",role=\"planner\",window=%q} ", window)
		_, rest, found := strings.Cut(recorder.Body.String(), series)
		value, _, _ := strings.Cut(rest, "\n")
		dollars, err := strconv.ParseFloat(value, 64)
		if !found || err != nil || dollars != 1.25 {
			t.Fatalf("scraped spend for %s = %q, want 1.25", window, value)
		}
		_, section, _ := strings.Cut(output, "Figures ("+window+")\n")
		section, _, _ = strings.Cut(section, "\nFigures (")
		assertText(t, section, fmt.Sprintf("  spend_dollars class=\"useful\" role=\"planner\" %.2f\n", dollars))
	}
}

// Checking only one readiness flag or printing after the first call can
// produce a partial report during startup.
func TestBudgetRequiresBothSnapshots(t *testing.T) {
	for _, tc := range []struct {
		missing, diagnostic string
	}{
		{"pacing", "budget pacing is not ready"},
		{"figures", "budget figures are not ready"},
	} {
		t.Run(tc.missing, func(t *testing.T) {
			f := setup(t)
			if tc.missing == "pacing" {
				if err := f.exporter.Update(measures.Records{}, f.now); err != nil {
					t.Fatal(err)
				}
			} else if _, err := f.pacing.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			code := cli.New(f.conn, token, &out, &stderr).Run(t.Context(), []string{"budget"})
			if code != 1 || out.Len() != 0 {
				t.Fatalf("budget exited %d with stdout %q, want 1 and empty stdout", code, out.String())
			}
			assertText(t, stderr.String(), "Unavailable: "+tc.diagnostic)
		})
	}
}

func TestBudgetRejectsArguments(t *testing.T) {
	f := setup(t)
	assertText(t, f.run(token, 2, "budget", "extra"), "Usage: seter budget")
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
