package workitem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/github"
	journeyjudge "github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/queue"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles/rolestest"
	"github.com/katl-dev/orchestrator/target"
)

const (
	issueNumber = 7
	defaultHead = "1111111111111111111111111111111111111111"
	botAccount  = 99
	planText    = "## Fix the parser\n\nReuse the existing registry parser.\n"
)

var planResult = rolestest.Planner(map[string]any{
	"steps": []map[string]string{{"title": "Fix the parser", "kind": "planned"}},
	"risk": []map[string]string{
		{"category": "security", "reason": "Parses registry input"},
		{"category": "trust", "reason": "Verifies bundle signatures"},
	},
})

type fakeRepository struct {
	state, cachedState              string
	liveLabels, cachedLabels        map[string]github.Attribution // A non-nil cachedLabels overrides liveLabels until invalidated.
	fieldValues                     map[string]string
	issueFields                     []issues.SingleSelectField
	openIssues                      []github.Issue
	milestone                       github.Milestone
	cacheMissing, issueMissing      bool
	prs                             []github.PR
	issueReads, prReads, freshReads int
	invalidations                   int
	closes                          int
	closeError                      error
	branch                          string
	moves                           int
	appIDError                      error
	appIDReads                      int
	changedPaths                    github.ChangedPaths
	changedErr                      error
	diffBase, diffHead              string
	diffReads, checkReads           int
	patchReads                      int
	patchBases                      []string
	checkWrites                     int
	reviewPosts                     []github.ReviewOutput
	reviewChecks                    []github.Check
	reviewQueuedChecks              []github.Check
	reviewCheckIDs                  []int64
	reviewPostErr, reviewCheckErr   error
	reviewLineAdded                 review.Added
	reviewLineReads                 int
	checkRuns                       []github.MergeCheckRun
	checkErr                        error
	annotations                     map[int64]*github.CheckAnnotation
	readAnnotation                  func(int64)
	jobLogs                         map[int64][]byte
	jobLogReads                     []int64
	readJobLog                      func(context.Context, int64, int) ([]byte, error)
	activity                        []github.Activity
	activityReads                   int
	comments                        []github.Comment
	prComments                      map[int][]github.Comment
	commentReads, creates, deletes  int
	patches                         int
	createCommentErr                error
	landCommentOnError              bool
	afterCreateComment              func()
	causeState                      string
	blockedBy                       []github.IssueRef
	blockWrites                     int
	blockError                      error
	skipBlockWrite                  bool
	blockerIssues                   map[int]github.Issue
	prCreates, prEdits              int
	writes                          []string
	labelErr                        error
	landLabelOnError                bool
	beforeEnsureLabel               func(string)
	labelErrFor                     string
	refreshPRErr                    error
	hideBranchPRs                   bool
	hideBranchPRNumber              int
	afterBranchPullRequests         func()
	normalizePullRequestTitle       bool
	createPullRequestErr            error
	editPullRequestErr              error
	afterCreatePullRequest          func()
	afterEditPullRequest            func()
	issueAuthor                     github.Actor
	issueTitle, issueBody           string
}

func (g *fakeRepository) OpenIssues() []github.Issue {
	open := slices.Clone(g.openIssues)
	if g.state == "OPEN" && !g.cacheMissing {
		open = append(open, github.Issue{Number: issueNumber, State: g.state, FieldValues: g.fieldValues, BlockedBy: g.blockedBy})
	}
	return open
}

func (g *fakeRepository) IssueFields() ([]issues.SingleSelectField, bool) {
	return g.issueFields, true
}

func (g *fakeRepository) Issue(_ context.Context, n int) (github.Issue, error) {
	g.issueReads++
	if n != issueNumber && g.causeState != "" {
		return github.Issue{Number: n, State: g.causeState}, nil
	}
	state := g.state
	labels := g.liveLabels
	if g.issueMissing && g.cachedState == "" && g.cachedLabels == nil {
		return github.Issue{}, github.ErrNotFound
	}
	if g.cachedState != "" {
		state = g.cachedState
	}
	if g.cachedLabels != nil {
		labels = g.cachedLabels
	}
	return github.Issue{Number: n, State: state, Labels: labels, FieldValues: g.fieldValues, Milestone: g.milestone, Author: g.issueAuthor, Body: g.issueBody}, nil
}

func (g *fakeRepository) KnownIssue(ctx context.Context, n int) (github.Issue, error) {
	if g.cacheMissing {
		return github.Issue{}, github.ErrNotFound
	}
	return g.Issue(ctx, n)
}

func (g *fakeRepository) RefreshIssue(_ context.Context, n int) (github.Issue, error) {
	g.freshReads++
	if issue, ok := g.blockerIssues[n]; ok {
		return issue, nil
	}
	if n == issueNumber && g.issueMissing {
		return github.Issue{}, github.ErrNotFound
	}
	return github.Issue{Number: n, State: g.state, Labels: g.liveLabels, BlockedBy: g.blockedBy, FieldValues: g.fieldValues, Milestone: g.milestone, Author: g.issueAuthor, Title: g.issueTitle, Body: g.issueBody}, nil
}

func (g *fakeRepository) InvalidateIssue(int) {
	g.invalidations++
	g.cachedState, g.cachedLabels = "", nil
}

func (g *fakeRepository) BranchActivity(context.Context, string) ([]github.Activity, error) {
	g.activityReads++
	return g.activity, nil
}

func (g *fakeRepository) BranchPullRequests(context.Context, string) ([]github.PR, error) {
	g.prReads++
	var prs []github.PR
	if !g.hideBranchPRs {
		prs = slices.DeleteFunc(slices.Clone(g.prs), func(pr github.PR) bool {
			return pr.Number == g.hideBranchPRNumber
		})
	}
	if after := g.afterBranchPullRequests; after != nil {
		g.afterBranchPullRequests = nil
		after()
	}
	return prs, nil
}

func (g *fakeRepository) RefreshPR(_ context.Context, number int) (github.PR, error) {
	if g.refreshPRErr != nil {
		return github.PR{}, g.refreshPRErr
	}
	for _, pr := range g.prs {
		if pr.Number == number {
			return pr, nil
		}
	}
	return github.PR{}, github.ErrNotFound
}

func (g *fakeRepository) PR(ctx context.Context, number int) (github.PR, error) {
	return g.RefreshPR(ctx, number)
}

func (*fakeRepository) DefaultBranch(context.Context) (string, error) {
	return "trunk", nil
}

func (g *fakeRepository) CreatePullRequest(_ context.Context, base, head, title, body string) (int64, error) {
	g.prCreates++
	if base != "trunk" || head != Branch(issueNumber) || g.branch == "" {
		return 0, errors.New("unexpected pull request base or head")
	}
	for _, pr := range g.prs {
		if pr.State == "OPEN" && pr.BaseRef == base && pr.HeadRef == head {
			return 0, &github.StatusError{Status: 422, Message: "A pull request already exists"}
		}
	}
	number := 100 + g.prCreates
	if g.normalizePullRequestTitle {
		title = strings.ToUpper(title)
	}
	g.prs = append(g.prs, github.PR{
		Number:  number,
		State:   "OPEN",
		BaseRef: base,
		HeadRef: head,
		HeadOID: g.branch,
		Title:   title,
		Body:    body,
		Author:  github.Actor{ID: botAccount},
	})
	g.writes = append(g.writes, "create")
	if g.afterCreatePullRequest != nil {
		g.afterCreatePullRequest()
	}
	if g.createPullRequestErr != nil {
		return 0, g.createPullRequestErr
	}
	return int64(number), nil
}

func (g *fakeRepository) EditPullRequest(_ context.Context, number int, title, body string) error {
	g.prEdits++
	for i := range g.prs {
		if g.prs[i].Number == number {
			if g.normalizePullRequestTitle {
				title = strings.ToUpper(title)
			}
			g.prs[i].Title, g.prs[i].Body = title, body
			g.writes = append(g.writes, "edit")
			if g.afterEditPullRequest != nil {
				g.afterEditPullRequest()
			}
			return g.editPullRequestErr
		}
	}
	return errors.New("edited unknown pull request")
}

func (g *fakeRepository) ChangedPaths(_ context.Context, base, head string) (github.ChangedPaths, error) {
	g.diffReads++
	g.diffBase, g.diffHead = base, head
	return g.changedPaths, g.changedErr
}

func (g *fakeRepository) MergeCheckRuns(context.Context, string) ([]github.MergeCheckRun, error) {
	g.checkReads++
	return g.checkRuns, g.checkErr
}

func (g *fakeRepository) ComparePatches(_ context.Context, base, _ string) ([]byte, error) {
	g.patchReads++
	g.patchBases = append(g.patchBases, base)
	return []byte("+change"), nil
}

func (g *fakeRepository) CompareCommits(context.Context, string, string) ([]github.ComparedCommit, error) {
	return []github.ComparedCommit{{SHA: "ahead", Title: "Queued change"}}, nil
}

func (g *fakeRepository) OpenDependants(_ context.Context, n int) ([]github.IssueRef, error) {
	var refs []github.IssueRef
	for _, issue := range g.openIssues {
		if issue.State == "OPEN" && slices.ContainsFunc(issue.BlockedBy, func(ref github.IssueRef) bool {
			return ref.Number == n && strings.EqualFold(ref.Repository, "o/r")
		}) {
			refs = append(refs, github.IssueRef{Number: issue.Number, Repository: "o/r"})
		}
	}
	return refs, nil
}

func (g *fakeRepository) AddBlockedBy(_ context.Context, _, blocker int) error {
	g.blockWrites++
	if !g.skipBlockWrite {
		g.blockedBy = append(g.blockedBy, github.IssueRef{Number: blocker, Repository: "o/r"})
	}
	return g.blockError
}

func (g *fakeRepository) FirstFailureAnnotation(_ context.Context, runID int64) (*github.CheckAnnotation, error) {
	if g.readAnnotation != nil {
		g.readAnnotation(runID)
	}
	return g.annotations[runID], nil
}

func (g *fakeRepository) JobLog(ctx context.Context, jobID int64, keep int) ([]byte, error) {
	g.jobLogReads = append(g.jobLogReads, jobID)
	if g.readJobLog != nil {
		return g.readJobLog(ctx, jobID, keep)
	}
	log, ok := g.jobLogs[jobID]
	if !ok {
		return nil, &github.StatusError{Status: 404}
	}
	return log[max(0, len(log)-keep):], nil
}

func (*fakeRepository) TreeDiff(context.Context, string, string) (github.ChangedPaths, error) {
	return github.ChangedPaths{}, errors.New("unexpected tree diff")
}

func (g *fakeRepository) KeepReview(ctx context.Context, _ time.Time, _ string, _ int, _ string, output github.ReviewOutput, post *github.ReviewRecord, scope github.Scope) (github.Progress, error) {
	g.reviewPosts = append(g.reviewPosts, output)
	if g.reviewPostErr != nil {
		return github.Progress{}, g.reviewPostErr
	}
	post.Submitted, post.Create.ObjectID = true, int64(len(g.reviewPosts))
	return github.Progress{Done: true}, scope.Save(ctx)
}

func (*fakeRepository) ReviewHTMLURL(pr int, id int64) string {
	return fmt.Sprintf("https://github.com/o/r/pull/%d#pullrequestreview-%d", pr, id)
}

func (g *fakeRepository) LineAdded(context.Context, string, string, field.Location) (review.Added, error) {
	g.reviewLineReads++
	return g.reviewLineAdded, nil
}

func (g *fakeRepository) KeepCheck(ctx context.Context, _ time.Time, intent *github.KeyedCreate, check github.Check, save func(context.Context) error) (github.Progress, error) {
	g.checkWrites++
	if check.Name != issues.ReviewCheckName(issues.ToolPrefix) {
		return github.Progress{}, errors.New("unexpected check write")
	}
	if check.Status == "queued" {
		g.reviewQueuedChecks = append(g.reviewQueuedChecks, check)
	} else {
		g.reviewChecks = append(g.reviewChecks, check)
		g.reviewCheckIDs = append(g.reviewCheckIDs, intent.ObjectID)
	}
	if g.reviewCheckErr != nil {
		return github.Progress{}, g.reviewCheckErr
	}
	intent.ObjectID = 1
	return github.Progress{Done: true}, save(ctx)
}

func (g *fakeRepository) EnsureLabel(ctx context.Context, number int, label string) error {
	if g.beforeEnsureLabel != nil {
		g.beforeEnsureLabel(label)
	}
	for i := range g.prs {
		pr := &g.prs[i]
		if pr.Number != number {
			continue
		}
		if slices.ContainsFunc(pr.Labels, func(current string) bool {
			return issues.SameLabel(current, label)
		}) {
			return nil
		}
		return g.AddLabel(ctx, number, label)
	}
	return errors.New("labelled unknown pull request")
}

func (g *fakeRepository) AddLabel(_ context.Context, number int, label string) error {
	for i := range g.prs {
		pr := &g.prs[i]
		if pr.Number != number {
			continue
		}
		var err error
		if g.labelErrFor == "" || g.labelErrFor == label {
			err = g.labelErr
		}
		if err == nil || g.landLabelOnError {
			pr.Labels = append(pr.Labels, label)
			g.writes = append(g.writes, "label:"+label)
		}
		return err
	}
	return errors.New("labelled unknown pull request")
}

func (g *fakeRepository) RemoveLabel(_ context.Context, number int, label string) error {
	for i := range g.prs {
		pr := &g.prs[i]
		if pr.Number == number {
			g.writes = append(g.writes, "unlabel:"+label)
			pr.Labels = slices.DeleteFunc(pr.Labels, func(current string) bool { return issues.SameLabel(current, label) })
			return nil
		}
	}
	return errors.New("unlabelled unknown pull request")
}

func (g *fakeRepository) AppAccountID(context.Context) (int64, error) {
	g.appIDReads++
	return botAccount, g.appIDError
}

func (g *fakeRepository) IssueComments(_ context.Context, issue int) ([]github.Comment, error) {
	g.commentReads++
	if issue != issueNumber {
		return nil, errors.New("unexpected issue comment lookup")
	}
	return slices.Clone(g.comments), nil
}

func (g *fakeRepository) PRComments(_ context.Context, pr int) ([]github.Comment, error) {
	g.commentReads++
	return slices.Clone(g.prComments[pr]), nil
}

func (g *fakeRepository) CreateComment(_ context.Context, issue int, body string) (int64, error) {
	g.creates++
	if issue != issueNumber && !slices.ContainsFunc(g.prs, func(pr github.PR) bool { return pr.Number == issue }) {
		return 0, errors.New("unexpected conversation comment create")
	}
	if g.createCommentErr != nil && !g.landCommentOnError {
		return 0, g.createCommentErr
	}
	id := 100 + int64(g.creates)
	comment := github.Comment{ID: id, Body: body, Author: github.Actor{ID: botAccount}}
	if issue == issueNumber {
		g.comments = append(g.comments, comment)
	} else {
		if g.prComments == nil {
			g.prComments = make(map[int][]github.Comment)
		}
		g.prComments[issue] = append(g.prComments[issue], comment)
	}
	if g.afterCreateComment != nil {
		g.afterCreateComment()
	}
	return id, g.createCommentErr
}

func (g *fakeRepository) UpdateComment(_ context.Context, id int64, body string) error {
	g.patches++
	for i := range g.comments {
		if g.comments[i].ID == id {
			g.comments[i].Body = body
			return nil
		}
	}
	for _, comments := range g.prComments {
		for i := range comments {
			if comments[i].ID == id {
				comments[i].Body = body
				return nil
			}
		}
	}
	return &github.StatusError{Status: 404}
}

func (g *fakeRepository) IssueComment(_ context.Context, id int64) (github.Comment, error) {
	for _, comment := range g.comments {
		if comment.ID == id {
			return comment, nil
		}
	}
	return github.Comment{}, github.ErrNotFound
}

func (g *fakeRepository) DeleteComment(_ context.Context, id int64) error {
	g.deletes++
	g.comments = slices.DeleteFunc(g.comments, func(comment github.Comment) bool { return comment.ID == id })
	for pr, comments := range g.prComments {
		g.prComments[pr] = slices.DeleteFunc(comments, func(comment github.Comment) bool { return comment.ID == id })
	}
	return nil
}

func (g *fakeRepository) CloseIssue(context.Context, int) error {
	g.state = "CLOSED"
	g.closes++
	return g.closeError
}

func (g *fakeRepository) ClosePullRequest(_ context.Context, number int) error {
	for i := range g.prs {
		if g.prs[i].Number == number && g.prs[i].State == "OPEN" {
			g.prs[i].State = "CLOSED"
			return nil
		}
	}
	return errors.New("unexpected pull request close")
}

func (g *fakeRepository) OpenPullRequestsBasedOn(_ context.Context, branch string) ([]int, error) {
	var stack []int
	for _, pr := range g.prs {
		if isOpenPullRequest(pr) && pr.BaseRef == branch {
			stack = append(stack, pr.Number)
		}
	}
	return stack, nil
}

func (g *fakeRepository) RemoveBlockedBy(context.Context, int, int) error {
	return errors.New("unexpected dependency unlink")
}

func (g *fakeRepository) BranchHead(context.Context, string) (string, error) {
	return g.branch, nil
}

func (g *fakeRepository) DeleteBranchAtHead(ctx context.Context, branch, head string) error {
	return g.UpdateBranch(ctx, branch, head, "")
}

func (g *fakeRepository) UpdateBranch(_ context.Context, branch, before, after string) error {
	if branch != Branch(issueNumber) || before != g.branch {
		return errors.New("unexpected branch compare")
	}
	g.branch = after
	g.moves++
	for i := range g.prs {
		if g.prs[i].State == "OPEN" && g.prs[i].HeadRef == branch {
			g.prs[i].HeadOID = after
		}
	}
	return nil
}

type fakeMaterial bool

func (m fakeMaterial) IssueMaterial(context.Context, int, string) (admission.Material, error) {
	return admission.Material{Admitted: bool(m)}, nil
}

func (m fakeMaterial) IssueMaterialFromSnapshot(ctx context.Context, issue github.Issue, readyLabel string) (admission.Material, error) {
	return m.IssueMaterial(ctx, issue.Number, readyLabel)
}

func (fakeMaterial) PRMaterial(context.Context, int, string, string) (admission.Material, error) {
	return admission.Material{}, nil
}

func (m fakeMaterial) HeadAdmitted(context.Context, controlplane.Key, string, string) (bool, error) {
	return bool(m), nil
}

type fixture struct {
	t    *testing.T
	key  controlplane.Key
	repo *fakeRepository
	now  time.Time
	reconciler
}

func fixtureAgents(primaryOff bool) *agent.Config {
	limit := agent.Limit{
		Window: "weekly",
		Length: 168 * time.Hour,
		Target: 90,
		Anchor: time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC),
	}
	return &agent.Config{
		Models: map[string]string{
			"fixture/plan":   "plan-model",
			"fixture/write":  "write-model",
			"fixture/debug":  "debug-model",
			"alternate/plan": "fallback-model",
		},
		Prices: map[string]agent.Price{
			"plan-model":     {Input: 1},
			"write-model":    {Input: 2},
			"debug-model":    {Input: 3},
			"fallback-model": {Input: 4},
		},
		Roles: map[string][]agent.Profile{
			planner: {
				{Harness: "fixture", Model: "plan", Effort: "high"},
				{Harness: "alternate", Model: "plan", Effort: "low"},
			},
			implementer:       {{Harness: "fixture", Model: "write", Effort: "medium"}},
			triager:           {{Harness: "fixture", Model: "plan", Effort: "high"}},
			debugger:          {{Harness: "fixture", Model: "debug", Effort: "high"}},
			logread.Role:      {{Harness: "fixture", Model: "plan", Effort: "low"}},
			resolver:          {{Harness: "fixture", Model: "plan", Effort: "low"}},
			fixer:             {{Harness: "fixture", Model: "write", Effort: "low"}},
			journeyjudge.Role: {{Harness: "fixture", Model: "plan", Effort: "low"}},
		},
		Pools: map[string]agent.Pool{
			"primary":  {Harness: "fixture", Limits: []agent.Limit{limit}, Off: primaryOff},
			"fallback": {Harness: "alternate", Limits: []agent.Limit{limit}},
		},
	}
}

func setup(t *testing.T, extra ...string) *fixture {
	t.Helper()
	return setupWithAgents(t, fixtureAgents(false), extra...)
}

func fixtureStore(t *testing.T) *controlplane.Store {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "seter.db")
	if _, err := controlplane.Init(ctx, path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(ctx, path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

const fixtureTarget = `
[commands]
check = ["test"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[intake]
required_section = "Done when"
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
`

func setupWithAgents(t *testing.T, agents *agent.Config, extra ...string) *fixture {
	t.Helper()
	ctx := t.Context()
	store := fixtureStore(t)
	if err := store.RecordTarget([]byte(fixtureTarget+strings.Join(extra, "\n")), defaultHead); err != nil {
		t.Fatal(err)
	}
	key := controlplane.IssueKey(issueNumber)
	if _, err := store.Write(ctx, key, controlplane.Change{
		Phase: "admitted",
		Data:  json.RawMessage(`{"issue":7}`),
		Cause: "admitted",
	}); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, key: key, repo: &fakeRepository{state: "OPEN"}, now: time.Now()}
	pacing, err := budget.New(store, agents, nil, budget.Config{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.reconciler = newReconciler(store, nil, pacing, f.repo, f.repo, fakeMaterial(true), nil)
	f.reconciler.now = func() time.Time { return f.now }
	f.leases = f.newLeases()
	return f
}

func (f *fixture) newLeases() *controlplane.Leases {
	return controlplane.NewLeases(f.store, controlplane.LeaseConfig{
		Now:           func() time.Time { return f.now },
		Admit:         f.budget.Admits,
		RecordReading: f.budget.RecordReading,
	})
}

func (f *fixture) pass() {
	f.t.Helper()
	if _, err := f.reconcile(f.t.Context(), f.key); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) sync(reports ...controlplane.AttemptReport) controlplane.SyncAnswer {
	f.t.Helper()
	return f.syncReport(controlplane.SyncReport{
		Attempts:  reports,
		Labels:    []string{"fixture", "alternate"},
		FreeSlots: map[string]int{"agent": 1},
	})
}

func (f *fixture) syncReport(report controlplane.SyncReport) controlplane.SyncAnswer {
	f.t.Helper()
	reply, err := f.leases.Sync(f.t.Context(), "worker", report)
	if err != nil {
		f.t.Fatal(err)
	}
	return reply
}

func (f *fixture) grant(role string, generation int64) controlplane.LeaseGrant {
	f.t.Helper()
	grants := f.sync().Granted
	if len(grants) != 1 || grants[0].Role != role || grants[0].Generation != generation {
		f.t.Fatalf("grants = %+v, want one %s at generation %d", grants, role, generation)
	}
	return grants[0]
}

func (f *fixture) requireProfile(grant controlplane.LeaseGrant, profile, model string, price agent.Price) {
	f.t.Helper()
	record, err := f.store.Attempt(f.t.Context(), grant.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if grant.Profile != profile || !maps.Equal(grant.Slots, map[string]int{"agent": 1}) ||
		!maps.Equal(record.Rates, map[string]agent.Price{model: price}) {
		f.t.Fatalf("profile, slots, rates = %q, %v, %v, want %q, one agent slot and %s at %+v",
			grant.Profile, grant.Slots, record.Rates, profile, model, price)
	}
}

func (f *fixture) noGrant() {
	f.t.Helper()
	if grants := f.sync().Granted; len(grants) != 0 {
		f.t.Fatalf("unexpected grants: %+v", grants)
	}
}

func (f *fixture) phase(want Phase) (controlplane.Resource, itemRecord) {
	f.t.Helper()
	row, err := f.store.Get(f.t.Context(), f.key)
	if err != nil || Phase(row.Phase) != want {
		f.t.Fatalf("stored phase = %q, want %q (error %v)", row.Phase, want, err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		f.t.Fatal(err)
	}
	return row, item
}

func harnessResult(t *testing.T, document string, session ...string) *controlplane.AttemptResult {
	t.Helper()
	stream, err := os.ReadFile("../../agent/fake/testdata/done.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	stream = bytes.Replace(stream, []byte(`"Result":{"status":"done"}`), []byte(`"Result":`+document), 1)
	if len(session) != 0 {
		end, err := json.Marshal(agent.Event{Kind: agent.EventEnd, End: agent.EndDone, Resume: (*agent.Session)(&session[0])})
		if err != nil {
			t.Fatal(err)
		}
		stream = bytes.Replace(stream, []byte(`{"Kind":"end","End":"done"}`), end, 1)
	}
	result := controlplane.AttemptResult{Outcome: measures.OutcomeDone, Usage: make(map[string]agent.Tokens)}
	if err := fake.New("", nil).Decode(nil, bytes.NewReader(stream), func(event agent.Event) error {
		if event.Kind == agent.EventResult {
			result.Body = event.Result
		}
		if event.Kind == agent.EventUsage {
			result.Usage[event.Usage.ModelID] = event.Usage.Tokens
		}
		if event.Kind == agent.EventEnd && event.Resume != nil {
			result.Session = string(*event.Resume)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return &result
}

func (f *fixture) uploadPlan(grant controlplane.LeaseGrant, text string) {
	f.t.Helper()
	if round, err := f.leases.RecordRoundFiles(f.t.Context(), "worker", grant.ID, grant.Generation, 1, map[string][]byte{
		"plan.md": []byte(text),
	}); err != nil || round != 1 {
		f.t.Fatalf("uploaded plan through round %d, error %v", round, err)
	}
}

// A restarted controller must respect a busy grant, settle each result only
// once, and observe a merged PR and a recorded close before acting again.
// Each role needs its own priced profile and only one agent slot.
func TestWorkItemLifecycle(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.pass()
	f.leases = f.newLeases()
	f.pass()
	f.phase(ToPlan)
	plan := f.grant(planner, 1)
	f.requireProfile(plan, "fixture/plan/high", "plan-model", agent.Price{Input: 1})
	if plan.StartHead != defaultHead {
		t.Fatalf("plan starts at %q, want the default branch commit", plan.StartHead)
	}
	f.leases = f.newLeases()
	f.pass()
	f.phase(AtWork)
	f.noGrant()

	f.uploadPlan(plan, planText)
	planned := controlplane.AttemptReport{ID: plan.ID, Generation: plan.Generation, Result: harnessResult(t, planResult)}
	if reply := f.sync(planned); len(reply.Acknowledged) != 0 {
		t.Fatalf("acknowledged plan before settlement: %v", reply.Acknowledged)
	}
	f.leases = f.newLeases()
	f.pass()
	f.phase(AtWork)
	if reply := f.sync(planned); !slices.Equal(reply.Acknowledged, []string{plan.ID}) || len(reply.Granted) != 0 {
		t.Fatalf("reply after plan settlement = %+v", reply)
	}
	f.pass()
	_, item := f.phase(ToImplement)
	wantRisk := []PlanRisk{{Category: "security", Reason: "Parses registry input"}, {Category: "trust", Reason: "Verifies bundle signatures"}}
	if len(item.Plans) != 1 || item.Plans[0].Generation != plan.Generation || item.Plans[0].Head != "" ||
		item.Plans[0].Text != planText || !slices.Equal(item.Plans[0].Risk, wantRisk) {
		t.Fatalf("stored plan = %+v, want generation %d, issue plan text and risks %v", item.Plans, plan.Generation, wantRisk)
	}
	author := f.grant(implementer, 2)
	f.requireProfile(author, "fixture/write/medium", "write-model", agent.Price{Input: 2})
	if !strings.Contains(author.Brief, "## Plan\n\n"+planText) {
		t.Fatalf("implementer brief has no recorded plan: %q", author.Brief)
	}
	f.leases = f.newLeases()
	f.pass()
	f.noGrant()
	record, err := f.store.Attempt(ctx, author.ID)
	if err != nil || !record.WritesBranch || record.Branch != Branch(issueNumber) || !slices.Equal(record.Charged, []int{issueNumber}) || record.StartHead != defaultHead {
		t.Fatalf("author record = %+v, error %v", record, err)
	}

	authored := controlplane.AttemptReport{ID: author.ID, Generation: author.Generation, Result: harnessResult(t, `{"status":"done"}`)}
	f.sync(authored)
	f.repo.prs = []github.PR{
		{Number: 42, HeadOID: "delivered", State: "OPEN"},
		{Number: 41, HeadOID: "other", State: "MERGED", UpdatedAt: f.now},
	}
	f.pass()
	f.leases = f.newLeases()
	f.pass()
	f.phase(WaitChecks)
	f.noGrant()
	for range 2 {
		if err := RecordReview(ctx, f.store, issueNumber, Review{Generation: 3, Head: "delivered", Verdict: review.Approve, Risky: true}); err != nil {
			t.Fatal(err)
		}
	}
	row, item := f.phase(WaitChecks)
	cfg, _, _ := f.store.Target()
	facts, err := f.observe(ctx, f.key, item, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	facts.ChecksPassed = true
	// Required-check collection belongs to the gate controller. Seed the
	// latest head's results after observing the store and GitHub.
	if _, err := f.advance(ctx, f.key, row, item, facts, target.Config{}, "", nil); err != nil {
		t.Fatal(err)
	}
	f.phase(ReadyToMerge)
	f.noGrant()
	events, err := f.store.Events(ctx, f.key)
	if err != nil || !slices.ContainsFunc(events, func(e controlplane.Event) bool {
		return e.To == string(ReadyToMerge) && strings.HasPrefix(e.Cause, "rule 16:")
	}) {
		t.Fatalf("missing rule 16 phase event: %+v (error %v)", events, err)
	}

	f.repo.prs[0].State = "MERGED"
	f.repo.cachedState = "OPEN"
	f.pass()
	f.pass()
	prReads, freshReads := f.repo.prReads, f.repo.freshReads
	f.pass()
	f.leases = f.newLeases()
	f.repo.cacheMissing = true
	f.pass()
	f.phase(Done)
	f.noGrant()
	if f.repo.prReads != prReads || f.repo.freshReads != freshReads {
		t.Fatalf("completed item made %d PR reads and %d fresh issue reads", f.repo.prReads-prReads, f.repo.freshReads-freshReads)
	}
	if f.repo.closes != 1 || f.repo.state != "CLOSED" {
		t.Fatalf("issue state %q after %d closes", f.repo.state, f.repo.closes)
	}

	f.repo.state = "OPEN"
	f.repo.cacheMissing = false
	f.pass()
	f.phase(Ready)
	if restarted := f.grant(implementer, 3); restarted.StartHead != defaultHead || f.repo.closes != 1 {
		t.Fatalf("reopened issue dispatched from %q after %d closes", restarted.StartHead, f.repo.closes)
	}
	f.leases = f.newLeases()
	f.pass()
	f.noGrant()
}

// A crash after the plan write but before settling must replay the same plan.
func TestWorkItemReplaysRecordedPlan(t *testing.T) {
	f := setup(t)
	f.pass()
	grant := f.grant(planner, 1)
	f.uploadPlan(grant, planText)
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: harnessResult(t, planResult)})
	attempt, err := f.store.Attempt(t.Context(), grant.ID)
	if err != nil || attempt.State != measures.StateEnded {
		t.Fatalf("planner attempt = %+v, error %v", attempt, err)
	}
	plan, err := f.readPlan(t.Context(), attempt)
	if err != nil {
		t.Fatal(err)
	}
	// Older records name the attempt by generation alone.
	plan.Attempt = ""
	if err := RecordPlan(t.Context(), f.store, issueNumber, plan); err != nil {
		t.Fatal(err)
	}
	f.reconciler = newReconciler(f.store, f.newLeases(), f.budget, f.repo, f.repo, fakeMaterial(true), nil)
	f.pass()
	f.pass()
	_, item := f.phase(ToImplement)
	if len(item.Plans) != 1 {
		t.Fatalf("plans after replay = %+v, want one", item.Plans)
	}
	if len(f.repo.comments) != 1 || item.Plans[0].Attempt != grant.ID ||
		item.Plans[0].Post.ObjectID != f.repo.comments[0].ID {
		t.Fatalf("plans after replay = %+v with %d comments, want a checkpoint for %s",
			item.Plans, len(f.repo.comments), grant.ID)
	}
	f.grant(implementer, 2)
}

// Trusting an ended report's outcome would record plans that failed the
// controller's own template. Ignoring a rejection would retry without bound.
func TestWorkItemRejectsUnusablePlans(t *testing.T) {
	type report struct {
		body string
		file *string
	}
	for _, tc := range []struct {
		name    string
		reports [2]report
	}{
		{
			"missing file and invalid result",
			[2]report{
				{planResult, nil},
				{`{"status":"plan","steps":[{"title":"Fix the parser","kind":"planned"}],"paths":[],"risk":[{"category":"unknown","reason":"Parses registry input"},{"category":"trust","reason":"Verifies bundle signatures"}],"need":null,"workflow":null,"journey":null}`, new(planText)},
			},
		},
		{"empty and whitespace-only files", [2]report{{planResult, new("")}, {planResult, new(" \n\t")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.pass()
			for i, report := range tc.reports {
				grant := f.grant(planner, int64(i+1))
				if report.file != nil {
					f.uploadPlan(grant, *report.file)
				}
				result := harnessResult(t, report.body)
				f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: result})
				f.pass()
				attempt, err := f.store.Attempt(t.Context(), grant.ID)
				if err != nil || attempt.State != measures.StateSettled || attempt.Settlement != measures.SettlementApplied ||
					attempt.Outcome != measures.OutcomeFailed || string(attempt.Result) != report.body ||
					attempt.Usage["model-a"].Input != 13 {
					t.Fatalf("rejected attempt %d = %+v, error %v", grant.Generation, attempt, err)
				}
				f.pass()
				_, item := f.phase(ToPlan)
				if len(item.Plans) != 0 {
					t.Fatalf("rejected attempt recorded plans: %+v", item.Plans)
				}
			}
			f.grant(debugger, 3)
		})
	}
}

// Trimming a valid plan would alter the text the planner gives the author.
func TestWorkItemImplementerReceivesVerbatimPlan(t *testing.T) {
	const text = "\nUse the existing parser.  "
	f := setup(t)
	f.pass()
	planned := f.grant(planner, 1)
	f.uploadPlan(planned, text)
	f.sync(controlplane.AttemptReport{ID: planned.ID, Generation: planned.Generation, Result: harnessResult(t, planResult)})
	f.pass()
	f.pass()
	_, item := f.phase(ToImplement)
	if len(item.Plans) != 1 || item.Plans[0].Text != text {
		t.Fatalf("stored plans = %+v, want one with text %q", item.Plans, text)
	}
	grant := f.grant(implementer, 2)
	if !strings.Contains(grant.Brief, "## Plan\n\n"+text+"\n") {
		t.Fatalf("implementer brief changed the plan: %q", grant.Brief)
	}
}

// Strict validation of a historical plan would discard it and its plan file
// solely because an inactive property is absent.
func TestWorkItemRecordsHistoricalPlan(t *testing.T) {
	f := setup(t)
	f.pass()
	grant := f.grant(planner, 1)
	f.uploadPlan(grant, planText)
	const body = `{"status":"plan","steps":[{"title":"Fix the parser","kind":"planned"}],"risk":[{"category":"security","reason":"Parses registry input"},{"category":"trust","reason":"Verifies bundle signatures"}],"workflow":null,"journey":null}`
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: harnessResult(t, body)})
	f.pass()
	f.deliveryState(grant.ID, measures.StateSettled, measures.OutcomeDone)
	f.pass()
	_, item := f.phase(ToImplement)
	if len(item.Plans) != 1 || item.Plans[0].Text != planText {
		t.Fatalf("stored plans = %+v, want one with text %q", item.Plans, planText)
	}
	f.grant(implementer, 2)
}

// A historical plan can omit workflow even though it is active for a plan.
func TestWorkItemRecordsPlanWithoutWorkflow(t *testing.T) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal([]byte(planResult), &result); err != nil {
		t.Fatal(err)
	}
	for _, property := range []string{"need", "workflow"} {
		if _, ok := result[property]; !ok {
			t.Fatalf("plan fixture is missing %q", property)
		}
		delete(result, property)
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t)
	f.pass()
	grant := f.grant(planner, 1)
	f.uploadPlan(grant, planText)
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: harnessResult(t, string(body))})
	f.pass()
	f.deliveryState(grant.ID, measures.StateSettled, measures.OutcomeDone)
	f.pass()
	_, item := f.phase(ToImplement)
	if len(item.Plans) != 1 || item.Plans[0].Text != planText {
		t.Fatalf("stored plans = %+v, want one with text %q", item.Plans, planText)
	}
	f.grant(implementer, 2)
}

// A planner report with duplicate risk properties must settle as one failure
// even when the last value and the uploaded plan are valid.
func TestWorkItemRejectsDuplicatePlannerRisk(t *testing.T) {
	f := setup(t)
	f.pass()
	grant := f.grant(planner, 1)
	f.uploadPlan(grant, planText)
	const body = `{"status":"plan","steps":[{"title":"Fix the parser","kind":"planned"}],"paths":[],"risk":true,"risk":[{"category":"security","reason":"Parses registry input"},{"category":"trust","reason":"Verifies bundle signatures"}],"need":null,"workflow":null,"journey":null}`
	result := harnessResult(t, body)
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: result})
	f.pass()
	attempt, err := f.store.Attempt(t.Context(), grant.ID)
	if err != nil || attempt.State != measures.StateSettled || attempt.Settlement != measures.SettlementApplied ||
		attempt.Outcome != measures.OutcomeFailed || string(attempt.Result) != body {
		t.Fatalf("rejected attempt = %+v, error %v", attempt, err)
	}
	f.pass()
	_, item := f.phase(ToPlan)
	if len(item.Plans) != 0 {
		t.Fatalf("rejected attempt recorded plans: %+v", item.Plans)
	}
	f.grant(planner, 2)
}

// Even a valid-looking document cannot turn a runner failure into a plan.
func TestWorkItemDoesNotRecordFailedPlanner(t *testing.T) {
	f := setup(t)
	f.pass()
	grant := f.grant(planner, 1)
	result := harnessResult(t, planResult)
	result.Outcome = measures.OutcomeFailed
	f.sync(controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation, Result: result})
	f.pass()
	f.pass()
	_, item := f.phase(ToPlan)
	if len(item.Plans) != 0 {
		t.Fatalf("failed attempt recorded plans: %+v", item.Plans)
	}
	f.grant(planner, 2)
}

// Reject ignoring no-plan, letting it override risk, or leaving stale direct
// demand queued after the controller observes risk.
func TestWorkItemNoPlanDispatch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		riskBefore bool
		riskQueued bool
		role       string
	}{
		{name: "direct", role: implementer},
		{name: "risk at admission", riskBefore: true, role: planner},
		{name: "risk while demand queued", riskQueued: true, role: planner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, riskLabelConfig)
			f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
			if tc.riskBefore {
				f.repo.liveLabels["risk/change"] = github.Attribution{}
			}
			f.pass()
			if !tc.riskBefore {
				f.phase(Ready)
			}
			if tc.riskQueued {
				f.repo.cachedLabels = maps.Clone(f.repo.liveLabels)
				f.repo.liveLabels["risk/change"] = github.Attribution{}
				f.rejectStaleIssuePass(Ready)
				f.pass()
				f.phase(ToPlan)
			}
			f.grant(tc.role, 1)
		})
	}
}

// Reject dispatching direct work from cached labels when the live issue
// already requires a plan, at first dispatch or after a failed attempt.
func TestWorkItemNoPlanDispatchReadsLiveLabels(t *testing.T) {
	noPlan := map[string]github.Attribution{issues.NoPlanLabel: {}}
	for _, tc := range []struct {
		name   string
		live   map[string]github.Attribution
		failed bool
	}{
		{name: "risk added", live: map[string]github.Attribution{issues.NoPlanLabel: {}, "risk/change": {}}},
		{name: "risk added after a failure", live: map[string]github.Attribution{issues.NoPlanLabel: {}, "risk/change": {}}, failed: true},
		{name: "no-plan removed", live: map[string]github.Attribution{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, riskLabelConfig)
			f.repo.liveLabels = noPlan
			f.pass()
			generation := int64(1)
			phase := Ready
			if tc.failed {
				grant := f.grant(implementer, generation)
				f.sync(controlplane.AttemptReport{
					ID:         grant.ID,
					Generation: grant.Generation,
					Result: &controlplane.AttemptResult{
						Outcome: measures.OutcomeFailed,
					},
				})
				f.pass()
				phase = AtWork
				generation++
			}
			f.repo.cachedLabels, f.repo.liveLabels = noPlan, tc.live
			f.rejectStaleIssuePass(phase)
			f.pass()
			f.phase(ToPlan)
			f.grant(planner, generation)
		})
	}
}

// rejectStaleIssuePass checks that the pass stopped at the mismatch, even
// when the stale facts would have chosen the same phase as the live ones.
func (f *fixture) rejectStaleIssuePass(phase Phase) {
	f.t.Helper()
	before, _ := f.phase(phase)
	reads, invalidations := f.repo.freshReads, f.repo.invalidations
	writes := len(f.repo.writes)
	f.pass()
	after, _ := f.phase(phase)
	f.noGrant()
	if after.Revision != before.Revision || len(f.repo.writes) != writes {
		f.t.Fatalf("stale pass changed revision %d to %d or wrote labels %v", before.Revision, after.Revision, f.repo.writes[writes:])
	}
	if f.repo.freshReads != reads+1 || f.repo.invalidations != invalidations+1 {
		f.t.Fatalf("stale pass made %d live issue reads and %d invalidations, want one of each",
			f.repo.freshReads-reads, f.repo.invalidations-invalidations)
	}
}

// Reject confirming only the labels that affect the numeric phase rule, or
// checking new work while skipping work on a PR or a spike.
func TestWorkItemDiscardsStaleIssueFacts(t *testing.T) {
	for _, tc := range []struct {
		name, state           string
		cached, live          map[string]github.Attribution
		openFix, issueMissing bool
		wantPhase             Phase
		wantRole              string
	}{
		{name: "closed", state: "CLOSED", wantPhase: Done},
		{name: "issue no longer exists", issueMissing: true, wantPhase: Done},
		{name: "held with no pull request", live: map[string]github.Attribution{issues.ActionNeededLabel: {}}, wantPhase: WaitMaintainer},
		{name: "held with open fix", live: map[string]github.Attribution{issues.ActionNeededLabel: {}}, openFix: true, wantPhase: WaitMaintainer},
		{
			name:      "spike becomes risky task",
			cached:    map[string]github.Attribution{"spike": {}},
			live:      map[string]github.Attribution{issues.NoPlanLabel: {}, "risk/change": {}},
			wantPhase: ToPlan,
			wantRole:  planner,
		},
		{name: "task becomes spike", live: map[string]github.Attribution{"spike": {}}, wantPhase: ToPlan, wantRole: investigator},
		{name: "task becomes design", live: map[string]github.Attribution{"design": {}}, wantPhase: ToPlan, wantRole: planner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agents := fixtureAgents(false)
			agents.Roles[investigator] = agents.Roles[implementer]
			f := setupWithAgents(t, agents, riskLabelConfig)
			f.repo.cachedState = "OPEN"
			f.repo.cachedLabels = tc.cached
			if f.repo.cachedLabels == nil {
				f.repo.cachedLabels = map[string]github.Attribution{}
			}
			f.repo.liveLabels = tc.live
			f.repo.issueMissing = tc.issueMissing
			if tc.state != "" {
				f.repo.state = tc.state
			}
			if tc.openFix {
				f.openCIHead()
				pr := f.repo.prs[0]
				if err := RecordReview(t.Context(), f.store, issueNumber, Review{
					Generation: 1,
					PR:         pr.Number,
					Head:       pr.HeadOID,
					Verdict:    review.Changes,
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.rejectStaleIssuePass("admitted")
			f.pass()
			f.phase(tc.wantPhase)
			if tc.wantRole == "" {
				f.noGrant()
			} else {
				f.grant(tc.wantRole, 1)
				if f.repo.freshReads != 2 {
					t.Fatalf("two passes made %d live issue reads, want one per pass", f.repo.freshReads)
				}
			}
		})
	}
}

// syncingMaterial lets a runner sync while dispatch assembles a brief.
type syncingMaterial struct {
	fakeMaterial
	sync func()
}

func (m syncingMaterial) IssueMaterialFromSnapshot(ctx context.Context, issue github.Issue, readyLabel string) (admission.Material, error) {
	m.sync()
	return m.fakeMaterial.IssueMaterialFromSnapshot(ctx, issue, readyLabel)
}

// Reject leaving direct demand grantable during the next brief's assembly,
// even if the controller had to refresh stale issue labels to find the risk.
func TestWorkItemRiskWithdrawsDirectDemandBeforeBrief(t *testing.T) {
	for _, name := range []string{"current cache", "stale cache"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, riskLabelConfig)
			f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
			f.pass()
			f.phase(Ready)
			if name == "stale cache" {
				f.repo.cachedLabels = maps.Clone(f.repo.liveLabels)
			}
			f.repo.liveLabels["risk/change"] = github.Attribution{}
			synced := false
			f.material = syncingMaterial{
				fakeMaterial: true,
				sync: func() {
					synced = true
					f.noGrant()
					f.phase(ToPlan)
				},
			}
			if name == "stale cache" {
				f.rejectStaleIssuePass(Ready)
				if synced {
					t.Fatal("stale pass assembled a brief")
				}
			}
			f.pass()
			if !synced {
				t.Fatal("no runner synced during dispatch")
			}
			f.grant(planner, 1)
		})
	}
}

// Reject suppressing the debugger that planning itself selects after failed
// Planners on a risky task that also has a no-plan label.
func TestWorkItemRiskKeepsPlannerDebuggerEscalation(t *testing.T) {
	f := setup(t, riskLabelConfig)
	f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}, "risk/change": {}}
	f.pass()
	for i, role := range []string{planner, planner, debugger, debugger} {
		grant := f.grant(role, int64(i+1))
		if i == 3 {
			break
		}
		f.sync(controlplane.AttemptReport{
			ID:         grant.ID,
			Generation: grant.Generation,
			Result: &controlplane.AttemptResult{
				Outcome: measures.OutcomeFailed,
			},
		})
		f.pass()
		f.pass()
		f.phase(ToPlan)
	}
}

// Reject letting one or more failures in direct delivery select an author
// when newly observed risk requires planning.
func TestWorkItemPlansAfterFailedDirectDelivery(t *testing.T) {
	for count, name := range []string{"one implementer", "two implementers", "two implementers and debugger"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, riskLabelConfig)
			f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
			f.pass()
			directRoles := []string{implementer, implementer, debugger}
			for i, role := range directRoles[:count+1] {
				grant := f.grant(role, int64(i+1))
				f.sync(controlplane.AttemptReport{
					ID:         grant.ID,
					Generation: grant.Generation,
					Result: &controlplane.AttemptResult{
						Outcome: measures.OutcomeFailed,
					},
				})
				f.pass()
				f.pass()
			}
			f.repo.liveLabels["risk/change"] = github.Attribution{}
			f.pass()
			f.phase(ToPlan)
			plan := f.grant(planner, int64(count+2))
			a, err := f.store.Attempt(t.Context(), plan.ID)
			if err != nil || a.WritesBranch || a.Branch != "" {
				t.Fatalf("planner got a write grant: lease = %+v, attempt = %+v, error = %v", plan, a, err)
			}
			reportPlan(f, plan, planText)
			f.pass()
			f.pass()
			author := f.grant(implementer, plan.Generation+1)
			if !strings.Contains(author.Brief, "## Plan\n\n"+planText) {
				t.Fatalf("implementer brief lacks the plan: %q", author.Brief)
			}
		})
	}
}

// Retrying the implementer a second time would skip the debugger. Dispatching
// it without the plan would lose the constraints on the fix.
func TestWorkItemDebuggerReceivesPlan(t *testing.T) {
	f := setup(t)
	f.pass()
	planned := f.grant(planner, 1)
	f.uploadPlan(planned, planText)
	f.sync(controlplane.AttemptReport{ID: planned.ID, Generation: planned.Generation, Result: harnessResult(t, planResult)})
	f.pass()
	f.pass()
	for gen := int64(2); gen <= 3; gen++ {
		grant := f.grant(implementer, gen)
		f.sync(controlplane.AttemptReport{
			ID:         grant.ID,
			Generation: grant.Generation,
			Result: &controlplane.AttemptResult{
				Outcome: measures.OutcomeFailed,
			},
		})
		f.pass()
		f.pass()
	}
	grant := f.grant(debugger, 4)
	if !strings.Contains(grant.Brief, "## Plan\n\n"+planText) {
		t.Fatalf("debugger brief has no recorded plan: %q", grant.Brief)
	}
}

// A plan written before a PR opened still binds its fix, even if a plan with
// an older generation appears later in the store.
func TestWorkItemFixBriefKeepsPlan(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	for _, plan := range []Plan{{Generation: 2, Text: planText}, {Generation: 1, Text: "old plan"}} {
		if err := RecordPlan(ctx, f.store, issueNumber, plan); err != nil {
			t.Fatal(err)
		}
	}
	f.repo.prs = []github.PR{{Number: 42, HeadOID: "delivered", State: "OPEN", Author: github.Actor{ID: botAccount}}}
	if err := RecordReview(ctx, f.store, issueNumber, Review{Generation: 3, Head: "delivered", Verdict: review.Changes}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(ToFix)
	grant := f.grant(implementer, 1)
	if !strings.Contains(grant.Brief, "## Plan\n\n"+planText+"\n## Pull request #42") || strings.Contains(grant.Brief, "old plan") {
		t.Fatalf("fix brief has the wrong plan: %q", grant.Brief)
	}
}

// A generic acceptance-section instruction gives the implementer no way to
// produce the marker a target with a custom required section expects.
func TestWorkItemImplementerBriefGivesAcceptanceMarker(t *testing.T) {
	f := setup(t)
	config := strings.Replace(fixtureTarget, `required_section = "Done when"`, `required_section = "Acceptance criteria"`, 1)
	if err := f.store.RecordTarget([]byte(config), defaultHead); err != nil {
		t.Fatal(err)
	}
	f.pass()
	planned := f.grant(planner, 1)
	f.uploadPlan(planned, planText)
	f.sync(controlplane.AttemptReport{ID: planned.ID, Generation: planned.Generation, Result: harnessResult(t, planResult)})
	f.pass()
	f.pass()
	grant := f.grant(implementer, 2)
	if !strings.Contains(grant.Brief, "`**Acceptance criteria:**`") {
		t.Fatalf("implementer brief lacks the exact acceptance marker: %q", grant.Brief)
	}
}

// A runner pushes the checkout head as Replaces for its first push. A delivery
// that starts from the default branch must compare the seeded work branch
// value instead, then use Replaces as usual for later rounds.
func TestWorkItemMovesDefaultBasedDelivery(t *testing.T) {
	for _, initial := range []string{"", "closed-head"} {
		name := "new branch"
		if initial != "" {
			name = "closed pull request"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			if initial == "" {
				if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 1}); err != nil {
					t.Fatal(err)
				}
			} else {
				f.repo.prs = []github.PR{{Number: 42, State: "CLOSED", HeadOID: initial}}
				f.repo.branch = initial
			}
			f.pass()
			grant := f.grant(implementer, 1)
			if grant.StartHead != defaultHead {
				t.Fatalf("checkout head = %q, want %q", grant.StartHead, defaultHead)
			}
			replaces := grant.StartHead
			for i, commit := range []string{"first-passing", "second-passing"} {
				push := controlplane.PushReport{
					Generation: grant.Generation,
					Push: controlplane.Push{
						AttemptID: grant.ID,
						Number:    int64(i + 1),
						Commit:    commit,
						Replaces:  replaces,
						Kind:      controlplane.PushPassing,
					},
				}
				report := controlplane.SyncReport{Pushes: []controlplane.PushReport{push}}
				if _, err := f.leases.Sync(t.Context(), "worker", report); err != nil {
					t.Fatal(err)
				}
				f.pass()
				f.leases = f.newLeases()
				f.pass()
				answer, err := f.leases.Sync(t.Context(), "worker", report)
				if err != nil || len(answer.PushAcks) != 1 || !answer.PushAcks[0].Moved ||
					f.repo.branch != commit || f.repo.moves != i+1 {
					t.Fatalf("push %d: branch %q after %d moves, acknowledgements %+v, error %v",
						i+1, f.repo.branch, f.repo.moves, answer.PushAcks, err)
				}
				replaces = commit
			}
		})
	}
}

// A lost write response is recovered from GitHub's state before retrying.
func TestWorkItemRecoversLostCloseResponse(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	f.repo.prs = []github.PR{{Number: 42, State: "MERGED"}}
	f.repo.closeError = errors.New("lost response")
	if _, err := f.reconcile(ctx, f.key); !errors.Is(err, f.repo.closeError) {
		t.Fatalf("close error = %v", err)
	}
	f.leases = f.newLeases()
	f.pass()
	f.phase(Done)
	recorded, err := f.store.StepRecorded(ctx, f.key, closeStep(42))
	if err != nil || !recorded || f.repo.closes != 1 {
		t.Fatalf("checkpoint recorded = %v after %d closes, error %v", recorded, f.repo.closes, err)
	}
}

// A manual close with a PR still open must not hide a later merge. The
// checkpoint lets an issue reopened after that merge stay open.
func TestWorkItemObservesMergeAfterManualIssueClose(t *testing.T) {
	f := setup(t)
	f.repo.state = "CLOSED"
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN"}}
	f.pass()
	f.phase(Done)

	f.repo.prs[0].State = "MERGED"
	f.pass()
	f.repo.state = "OPEN"
	f.pass()
	f.phase(Ready)
	if f.repo.closes != 0 {
		t.Fatalf("reopened issue was closed %d times", f.repo.closes)
	}
}

// Reject an unstaged triage decision masking a maintainer's close and
// retaining the runner's directory or polling GitHub after closure.
func TestClosedIssueWithPendingTriageReleasesWorkItem(t *testing.T) {
	f := setup(t)
	decision := triageDecision{
		Generation: 3,
		Result:     json.RawMessage(redoDecision),
		Input:      &controlplane.TriageInput{SourceRevision: "admitted", Stop: "stop"},
	}
	if err := recordTriageDecision(t.Context(), f.store, issueNumber, decision); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(ToTriage)
	f.repo.cachedState = "OPEN"
	f.repo.state = "CLOSED"
	f.pass()
	_, item := f.phase(Done)
	if !item.ClosedObserved || len(item.TriageDecisions) != 1 || item.TriageDecisions[0].Progress.Completed {
		t.Fatalf("closure did not preserve the unapplied decision: %+v", item)
	}
	reply := f.syncReport(controlplane.SyncReport{WorkItems: []string{f.key.ID}})
	if !slices.Equal(reply.Released, []string{f.key.ID}) {
		t.Fatalf("released directories = %v", reply.Released)
	}
	f.repo.cacheMissing = true
	issueReads, freshReads := f.repo.issueReads, f.repo.freshReads
	f.pass()
	f.phase(Done)
	if f.repo.issueReads != issueReads || f.repo.freshReads != freshReads {
		t.Fatal("settled closure still reads the issue live")
	}
}

func TestSyncReleasesWorkItemFromStoredPhase(t *testing.T) {
	f := setup(t)
	items := []string{f.key.ID}
	sync := func(runner string, want []string) {
		t.Helper()
		issueReads, prReads, freshReads := f.repo.issueReads, f.repo.prReads, f.repo.freshReads
		reply, err := f.leases.Sync(t.Context(), runner, controlplane.SyncReport{WorkItems: items})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(reply.Released, want) {
			t.Fatalf("runner %s released %q, want %q", runner, reply.Released, want)
		}
		if f.repo.issueReads != issueReads || f.repo.prReads != prReads || f.repo.freshReads != freshReads {
			t.Fatalf("sync for runner %s read GitHub", runner)
		}
	}

	f.repo.state = "CLOSED"
	sync("early", nil)
	f.pass()
	sync("late", items)
	f.repo.state = "OPEN"
	sync("late", items)
}

// A hold after posting demand must remove the old request before the runner
// asks for a lease.
func TestWorkItemWithdrawsDemandOnHold(t *testing.T) {
	f := setup(t)
	f.pass()
	f.phase(ToPlan)
	if _, err := f.store.Write(t.Context(), controlplane.Key{Kind: controlplane.Decision, ID: "hold/7/spend/cap"}, controlplane.Change{
		Phase: "held",
		Data:  json.RawMessage(`{"request":{"Number":7,"Category":"spend","Cause":"cap"}}`),
		Cause: "held",
	}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(WaitMaintainer)
	f.noGrant()
}

// Dispatch must step past an off pool even when its profile comes first.
func TestWorkItemDispatchUsesNextPool(t *testing.T) {
	f := setupWithAgents(t, fixtureAgents(true))
	if _, err := f.budget.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.requireProfile(f.grant(planner, 1), "alternate/plan/low", "fallback-model", agent.Price{Input: 4})
}

func TestWorkItemDispatchWaitsWhenAllPoolsAreOff(t *testing.T) {
	agents := fixtureAgents(true)
	fallback := agents.Pools["fallback"]
	fallback.Off = true
	agents.Pools["fallback"] = fallback
	f := setupWithAgents(t, agents)
	if _, err := f.budget.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(ToPlan)
	f.noGrant()
}

// A spent budget must withdraw an earlier demand. Let admission reopen
// without a WorkItem pass so the lease filter cannot hide stale demand.
func TestWorkItemDispatchWithdrawsWhenPoolsAreSpent(t *testing.T) {
	f := setup(t)
	f.pass()
	f.phase(ToPlan)
	reset := f.now.Add(time.Minute)
	for _, pool := range []string{"primary", "fallback"} {
		err := f.budget.RecordReading(t.Context(), pool, f.now, agent.PlanUsage{Limits: []agent.LimitRow{
			{Window: agent.WindowWeekly, Used: 100, ResetsAt: reset},
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.budget.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.noGrant()

	f.now = reset
	if _, err := f.budget.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.noGrant()
	f.pass()
	f.grant(planner, 1)
}

// Either a missing slot requirement or a missing harness requirement would
// let an unsuitable runner consume the pending job.
func TestWorkItemDispatchRequiresAgentSlotAndHarness(t *testing.T) {
	f := setup(t)
	f.pass()
	for _, report := range []controlplane.SyncReport{
		{Labels: []string{"fixture"}, FreeSlots: map[string]int{"build": 1}},
		{Labels: []string{"alternate"}, FreeSlots: map[string]int{"agent": 1}},
	} {
		if grants := f.syncReport(report).Granted; len(grants) != 0 {
			t.Fatalf("runner with labels %v and slots %v got grants %+v", report.Labels, report.FreeSlots, grants)
		}
	}
	reply := f.syncReport(controlplane.SyncReport{Labels: []string{"fixture"}, FreeSlots: map[string]int{"agent": 1}})
	if len(reply.Granted) != 1 || reply.Granted[0].Profile != "fixture/plan/high" {
		t.Fatalf("matching runner got grants %+v, want one planner lease", reply.Granted)
	}
}

// An expiry or an applied failure counts once against the job across phases
// and restarts. A late fenced result does not count the same expiry again.
func TestWorkItemRetriesFailureThenDispatchesDebugger(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "failed result"
		if expired {
			name = "expired lease"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			fail := func(grant controlplane.LeaseGrant) {
				report := controlplane.AttemptReport{ID: grant.ID, Generation: grant.Generation}
				if expired {
					f.now = f.now.Add(grant.TimeLeft + time.Second)
				} else {
					report.Result = &controlplane.AttemptResult{Outcome: measures.OutcomeFailed}
				}
				f.sync(report)
				f.leases = f.newLeases()
				if !expired {
					f.pass()
					f.noGrant()
				}
				f.pass()
			}
			f.pass()
			first := f.grant(planner, 1)
			fail(first)
			second := f.grant(planner, 2)
			if expired {
				f.sync(controlplane.AttemptReport{
					ID:         first.ID,
					Generation: first.Generation,
					Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
				})
			}
			fail(second)
			_, item := f.phase(ToPlan)
			if item.NextRole != debugger {
				t.Fatalf("next role = %q, want %q", item.NextRole, debugger)
			}
			grant := f.grant(debugger, 3)
			f.requireProfile(grant, "fixture/debug/high", "debug-model", agent.Price{Input: 3})
			f.leases = f.newLeases()
			f.pass()
			f.noGrant()
		})
	}
}

// A stale stored ready phase cannot authorise a merge once a live read says
// the issue is closed, even if the cached issue had been open.
func TestMergeReadinessReadsClosedIssue(t *testing.T) {
	f := setup(t)
	row, err := f.store.Get(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Write(t.Context(), f.key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            string(ReadyToMerge),
		Data:             row.Data,
		Cause:            "reviewed and checked",
	}); err != nil {
		t.Fatal(err)
	}
	f.repo.prs = []github.PR{{Number: 24, HeadOID: "head", State: "OPEN"}}
	f.repo.cachedState = "OPEN"
	f.repo.state = "CLOSED"
	pr, head, err := f.mergeReady(t.Context(), f.key)
	if err != nil || pr != 0 || head != "" || f.repo.freshReads == 0 {
		t.Fatalf("readiness for closed issue = %d %q, %v", pr, head, err)
	}
}

// Rejects approving a different head or ignoring a prerequisite of rule 16.
func TestReadyHeadUsesComputedFacts(t *testing.T) {
	f := Facts{
		PR:           &PRFact{Number: 24, Head: "current"},
		ChecksPassed: true,
		ReviewRounds: 3,
		Reviews:      []Review{{Generation: 1, Head: "current", Verdict: review.Approve}},
	}
	if pr, head := readyHead(f); pr != 24 || head != "current" {
		t.Fatalf("ready head = %d %q", pr, head)
	}
	for _, change := range []func(*Facts){
		func(f *Facts) { f.IssueClosed = true },
		func(f *Facts) { f.Hold = true },
		func(f *Facts) {
			f.Reviews = []Review{{Generation: 1, Head: "current", Verdict: review.Approve, Dispositions: []review.Disposition{review.Nit}}}
		},
		func(f *Facts) { f.ChecksPassed = false },
		func(f *Facts) { f.PR = &PRFact{Number: 24, Head: "other"} },
	} {
		snapshot := f
		change(&snapshot)
		if pr, head := readyHead(snapshot); pr != 0 || head != "" {
			t.Fatalf("head computed ready from %+v: %d %q", snapshot, pr, head)
		}
	}
}

// Rejects relying only on stored holds or on the cached issue, and losing a
// recorded hold on a closed or merged PR or deriving one from its label alone.
func TestMergeReadinessHonorsActionNeededLabels(t *testing.T) {
	for _, test := range []struct {
		name         string
		issueLabel   bool
		prLabel      bool
		recordedHold bool
		prState      string
		want         Phase
	}{
		{name: "live issue", issueLabel: true, prState: "OPEN", want: WaitMaintainer},
		{name: "open PR", prLabel: true, prState: "OPEN", want: WaitMaintainer},
		{name: "closed PR", prLabel: true, prState: "CLOSED", want: Ready},
		{name: "merged PR", prLabel: true, prState: "MERGED", want: Done},
		{name: "held closed PR", prLabel: true, recordedHold: true, prState: "CLOSED", want: WaitMaintainer},
		{name: "held merged PR", prLabel: true, recordedHold: true, prState: "MERGED", want: WaitMaintainer},
		{name: "no label", prState: "OPEN", want: ReadyToMerge},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setup(t)
			f.repo.cachedState = "OPEN"
			pr := github.PR{Number: 24, HeadOID: "head", State: test.prState}
			if test.issueLabel {
				f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
			}
			if test.prLabel {
				pr.Labels = []string{issues.ActionNeededLabel}
			}
			f.repo.prs = []github.PR{pr}
			if test.recordedHold {
				if _, err := f.store.Write(t.Context(), controlplane.Key{Kind: controlplane.Decision, ID: "hold/7/spend/cap"}, controlplane.Change{
					Phase: "open",
					Cause: "action-needed label set",
					Data:  json.RawMessage(`{"request":{"Number":7,"Category":"spend","Cause":"cap"},"pr":24}`),
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := RecordReview(t.Context(), f.store, issueNumber, Review{Generation: 1, Head: pr.HeadOID, Verdict: review.Approve}); err != nil {
				t.Fatal(err)
			}
			cfg, _, _ := f.store.Target()
			facts, err := f.observe(t.Context(), f.key, itemRecord{Issue: issueNumber}, cfg, true)
			if err != nil {
				t.Fatal(err)
			}
			facts.ChecksPassed = true
			phase, _ := Compute(facts)
			number, head := readyHead(facts)
			if phase != test.want || (number != 0 && head != "") != (test.want == ReadyToMerge) {
				t.Fatalf("phase %s, ready #%d at %q, want %s", phase, number, head, test.want)
			}
		})
	}
}

// Rejects considering only the most recent removal when A is restored
// after both A and B were removed from the queue.
func TestRestoredHeadStillShowsItsUnsettledRemoval(t *testing.T) {
	f := setup(t)
	f.repo.prs = []github.PR{{Number: 24, HeadOID: "A", State: "OPEN"}}
	record := MergeRecord{
		PR:   24,
		Head: "B",
		Removals: []MergeRemoval{
			{PR: 24, Head: "A", RemovalEvent: queue.RemovalEvent{ID: "removal-a", Reason: "failed_checks"}},
			{PR: 24, Head: "B", RemovalEvent: queue.RemovalEvent{ID: "removal-b", Reason: "failed_checks"}},
		},
	}
	if err := WriteMerge(t.Context(), f.store, f.key, controlplane.Resource{}, record, MergeRemoved, "", "queue removals"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(SettleRemoval)
	f.repo.prs[0].HeadOID = "C"
	f.pass()
	f.phase(WaitChecks)
}

// Rejects deciding a removal of an inactive head or treating an unavailable
// App account lookup as a human removal.
func TestManualRemovalWaitsForItsHeadAndAppAccount(t *testing.T) {
	f := setup(t)
	f.repo.prs = []github.PR{{Number: 24, HeadOID: "B", State: "OPEN"}}
	f.repo.appIDError = errors.New("App account unavailable")
	record := MergeRecord{
		PR:   24,
		Head: "A",
		Removals: []MergeRemoval{{
			PR:           24,
			Head:         "A",
			RemovalEvent: queue.RemovalEvent{ID: "manual", Reason: "manual", ActorID: botAccount},
		}},
	}
	if err := WriteMerge(t.Context(), f.store, f.key, controlplane.Resource{}, record, MergeRemoved, "", "queue removal"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(WaitChecks)
	if f.repo.appIDReads != 0 {
		t.Fatal("looked up the App for an inactive head")
	}
	f.repo.prs[0].HeadOID = "A"
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, f.repo.appIDError) {
		t.Fatalf("reconcile error = %v, want App account lookup error", err)
	}
	f.phase(SettleRemoval)
	current, _, err := LoadMerge(t.Context(), f.store, f.key)
	if err != nil || current.Removals[0].Hold != "" || current.Removals[0].Settled != "" {
		t.Fatalf("removals = %v, want no decision after failed lookup, error %v", current.Removals, err)
	}
	f.repo.appIDError = nil
	f.pass()
	f.pass()
	f.phase(WaitChecks)
	current, _, err = LoadMerge(t.Context(), f.store, f.key)
	if err != nil || current.Removals[0].Hold != "" || current.Removals[0].Settled != "app" {
		t.Fatalf("removals = %v, want App settlement without a hold, error %v", current.Removals, err)
	}
}

// Rejects looking up the App for an actor with a readable login and no ID,
// and losing the available identity when GitHub supplies only an account ID.
func TestManualRemovalWithPartialActor(t *testing.T) {
	for _, test := range []struct {
		name  string
		actor queue.RemovalEvent
		reads int
		want  string
	}{
		{name: "login only", actor: queue.RemovalEvent{ActorLogin: "operator"}, want: "`operator` manually removed"},
		{name: "ID only", actor: queue.RemovalEvent{ActorID: 50}, reads: 1, want: "account ID 50 manually removed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setup(t)
			removal := MergeRemoval{RemovalEvent: test.actor}
			if err := f.decideManualRemoval(t.Context(), &removal); err != nil {
				t.Fatal(err)
			}
			if f.repo.appIDReads != test.reads || !strings.Contains(removal.Hold, test.want) || removal.Settled != "" {
				t.Fatalf("App account reads = %d, removal = %+v", f.repo.appIDReads, removal)
			}
		})
	}
}

// Reject carrying a failure streak across a change in planning mode, and
// losing the Planner streak when the debugger also failed.
func TestNextRoleFollowsPlanningMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		phase    Phase
		failures []string
		role     string
	}{
		{"removed no-plan", ToPlan, []string{implementer, implementer, debugger}, planner},
		{"added no-plan", Ready, []string{planner}, implementer},
		{"planned work to implement", ToImplement, []string{planner}, implementer},
		{"open pull request to fix", ToFix, []string{planner}, implementer},
		{"failed planners", ToPlan, []string{planner, planner}, debugger},
		{"failed planners and debugger", ToPlan, []string{planner, planner, debugger}, debugger},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f Facts
			for _, role := range tc.failures {
				f.Attempts = append(f.Attempts, controlplane.AttemptRecord{
					Grant:      controlplane.Grant{Role: role},
					State:      measures.StateSettled,
					Settlement: measures.SettlementApplied,
					Outcome:    measures.OutcomeFailed,
				})
			}
			if role := nextRole(tc.phase, f); role != tc.role {
				t.Errorf("next role = %q, want %q", role, tc.role)
			}
		})
	}
}

// Mechanical rebases neither add to nor interrupt the model failure streak.
func TestNextRoleIgnoresRebases(t *testing.T) {
	rebase := controlplane.AttemptRecord{
		Grant: controlplane.Grant{Role: controlplane.RebaseRole, Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: "onto"}}},
		State: measures.StateExpired,
	}
	if got := nextRole(ToImplement, Facts{Attempts: []controlplane.AttemptRecord{rebase, rebase}}); got != implementer {
		t.Fatalf("two expired rebases selected %q, want implementer", got)
	}
	failed := controlplane.AttemptRecord{
		Grant:      controlplane.Grant{Role: implementer},
		State:      measures.StateSettled,
		Outcome:    measures.OutcomeFailed,
		Settlement: measures.SettlementApplied,
	}
	rebase.State, rebase.Outcome, rebase.Settlement = measures.StateSettled, measures.OutcomeDone, measures.SettlementApplied
	if got := nextRole(ToImplement, Facts{Attempts: []controlplane.AttemptRecord{failed, rebase, failed}}); got != debugger {
		t.Fatalf("a rebase between model failures selected %q, want debugger", got)
	}
}

// An expired rebase with reported usage must not provide a second model
// failure that advances a work item to the debugger.
func TestNextRoleIgnoresRecordedRebaseTurns(t *testing.T) {
	store := fixtureStore(t)
	ctx := t.Context()
	failed, err := store.GrantAttempt(ctx, controlplane.Grant{WorkItem: "7", Role: implementer})
	if err != nil {
		t.Fatal(err)
	}
	if _, apply, err := store.EndAttempt(ctx, failed.ID, controlplane.AttemptResult{Outcome: measures.OutcomeFailed}); err != nil || !apply {
		t.Fatalf("end implementer attempt = %t (%v)", apply, err)
	}
	if applied, err := store.SettleApplied(ctx, failed.ID); err != nil || !applied {
		t.Fatalf("settle implementer attempt = %t (%v)", applied, err)
	}
	rebase, err := store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: "7",
		Runner:   "worker",
		Role:     controlplane.RebaseRole,
		Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{
			Onto: "base",
			Turns: []controlplane.TurnGrant{
				{Role: "resolver", Profile: "test/m/default"},
				{Role: "fixer", Profile: "test/n/default"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	if err := leases.RecordTurnUsage(ctx, "worker", rebase.ID, rebase.Generation, controlplane.TurnUsage{
		Role:  "resolver",
		Usage: controlplane.UsageSnapshot{Sequence: 1, Usage: map[string]agent.Tokens{"m": {Input: 100}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := leases.RecordTurnUsage(ctx, "worker", rebase.ID, rebase.Generation, controlplane.TurnUsage{
		Role:  "fixer",
		Usage: controlplane.UsageSnapshot{Sequence: 1, Usage: map[string]agent.Tokens{"n": {Input: 20}}},
	}); err != nil {
		t.Fatal(err)
	}
	if expired, err := store.ExpireAttempt(ctx, rebase.ID); err != nil || !expired {
		t.Fatalf("expire rebase = %t (%v)", expired, err)
	}
	attempts, err := store.WorkItemAttempts(ctx, "7")
	if err != nil || len(attempts) != 2 || attempts[1].ID != rebase.ID || len(attempts[1].Turns) != 2 {
		t.Fatalf("work item attempts = %+v (%v)", attempts, err)
	}
	if got := nextRole(ToImplement, Facts{Attempts: attempts}); got != implementer {
		t.Fatalf("selected %q after one failed implementer and an expired rebase, want implementer", got)
	}
}
