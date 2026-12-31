package workitem

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type groomAdmitter struct{}

func (groomAdmitter) IssueAdmitted(context.Context, github.Issue, string) (bool, error) {
	return true, nil
}

type groomFixture struct {
	t *testing.T
	reconciler
	api    *githubtest.Server
	client *github.Client
	holds  *holdtest.GitHub
	key    controlplane.Key
	pr     PRFact
	now    time.Time
	path   string
	cap    int
}

func setupGroom(t *testing.T, result string, cap int) *groomFixture {
	t.Helper()
	api, client := githubtest.New(t)
	g := &groomFixture{
		t:      t,
		api:    api,
		client: client,
		holds:  holdtest.NewGitHub(),
		key:    controlplane.IssueKey(issueNumber),
		now:    time.Now(),
		path:   filepath.Join(t.TempDir(), "groom.db"),
		cap:    cap,
		pr:     PRFact{Number: 42, Head: deliveryHead, Merged: true},
	}
	if _, err := controlplane.Init(t.Context(), g.path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	g.reopen()
	t.Cleanup(func() { _ = g.store.Close() })
	if _, err := g.store.Write(t.Context(), g.key, controlplane.Change{Phase: string(Grooming), Cause: "admitted", Data: json.RawMessage(`{"issue":7}`)}); err != nil {
		t.Fatal(err)
	}
	g.seed(issueNumber, "Which approach should we choose?", "Evidence is needed.")
	api.Issues[0].Labels = []string{spikeLabel, "area/ui"}
	g.seed(12, "Waiting on evidence", "Implement the selected option.")
	g.seed(13, "Later dependant", "Work on the chosen option.")
	api.Blockers[12] = []github.IssueRef{{Number: issueNumber, Repository: "o/r"}}
	api.Blockers[13] = []github.IssueRef{{Number: issueNumber, Repository: "o/r"}}
	api.PageSize = 1
	if result != "" {
		g.writer(controlplane.Grant{Role: investigator, SpikeDependants: []controlplane.SpikeDependant{{Number: 12}}}, deliveryHead, *harnessResult(t, result))
	}
	g.pr.MergedAt = time.Now()
	return g
}

func (g *groomFixture) reopen() {
	g.t.Helper()
	if g.store != nil {
		if err := g.store.Close(); err != nil {
			g.t.Fatal(err)
		}
	}
	store, err := controlplane.Open(g.t.Context(), g.path, "o/r")
	if err != nil {
		g.t.Fatal(err)
	}
	cfg := strings.Replace(fixtureTarget, `spike = ["spike"]`, `spike = ["kind/question"]`, 1)
	cfg = strings.Replace(cfg, "[labels]", "[labels]\ntask = [\"kind/task\"]\n"+journeyLabels, 1)
	if err := store.RecordTarget([]byte(cfg), defaultHead); err != nil {
		g.t.Fatal(err)
	}
	cache := github.NewCache(g.client, nil, nil)
	holds, err := decisions.New(store, g.holds, nil, decisions.Config{Prefix: "kindling", Now: func() time.Time { return g.now }})
	if err != nil {
		g.t.Fatal(err)
	}
	g.reconciler = newReconciler(store, controlplane.NewLeases(store, controlplane.LeaseConfig{}), nil, g.client, cache, nil, holds)
	g.reconciler.now = func() time.Time { return g.now }
	g.filer, err = filing.New(store, g.client, cache, groomAdmitter{}, holds, filing.Config{MaxBatch: g.cap, Now: g.reconciler.now})
	if err != nil {
		g.t.Fatal(err)
	}
}

func (g *groomFixture) seed(n int, title, body string) {
	g.api.Issues = append(g.api.Issues, githubtest.TestIssue{PostedIssue: githubtest.PostedIssue{Number: n, Title: title, Body: body}, AuthorID: 1, State: "OPEN"})
}

func (g *groomFixture) writer(grant controlplane.Grant, head string, result controlplane.AttemptResult) string {
	g.t.Helper()
	ctx := g.t.Context()
	grant.WorkItem, grant.Runner, grant.Grace = g.key.ID, "worker", time.Hour
	grant.WritesBranch, grant.Branch = true, Branch(issueNumber)
	attempt, err := g.store.GrantAttempt(ctx, grant)
	if err != nil {
		g.t.Fatal(err)
	}
	if _, move, err := g.store.RecordPush(ctx, controlplane.Push{AttemptID: attempt.ID, Number: 1, Kind: controlplane.PushPassing, Commit: head}); err != nil || !move {
		g.t.Fatalf("record push: %v, %v", move, err)
	}
	if err := g.store.RecordPushOutcome(ctx, attempt.ID, 1, controlplane.PushMoved); err != nil {
		g.t.Fatal(err)
	}
	if _, ok, err := g.store.EndAttempt(ctx, attempt.ID, result); !ok || err != nil {
		g.t.Fatalf("end: %v, %v", ok, err)
	}
	if _, err := g.store.SettleApplied(ctx, attempt.ID); err != nil {
		g.t.Fatal(err)
	}
	return attempt.ID
}

func (g *groomFixture) facts() Facts {
	g.t.Helper()
	state := "OPEN"
	if g.pr.Merged {
		state = "MERGED"
	}
	g.api.PullRequests = []github.PR{{Number: g.pr.Number, HeadRef: Branch(issueNumber), HeadOID: g.pr.Head, State: state, Merged: g.pr.Merged, MergedAt: g.pr.MergedAt}}
	row, err := g.store.Get(g.t.Context(), g.key)
	if err != nil {
		g.t.Fatal(err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		g.t.Fatal(err)
	}
	cfg, _, _ := g.store.Target()
	f, err := g.observe(g.t.Context(), g.key, item, cfg, true)
	if err != nil {
		g.t.Fatal(err)
	}
	return f
}

func (g *groomFixture) pass() error {
	g.t.Helper()
	f := g.facts()
	phase, _ := Compute(f)
	if phase != Grooming && (phase != WaitMaintainer || len(f.groomHolds) == 0) {
		return nil
	}
	row, err := g.store.Get(g.t.Context(), g.key)
	if err != nil {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return err
	}
	cfg, _, _ := g.store.Target()
	after, err := g.groom(g.t.Context(), g.key, row, item, f, cfg)
	g.now = g.now.Add(max(after, time.Minute))
	return err
}

func (g *groomFixture) advanceOnce(f Facts) {
	g.t.Helper()
	row, err := g.store.Get(g.t.Context(), g.key)
	if err != nil {
		g.t.Fatal(err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		g.t.Fatal(err)
	}
	cfg, commit, _ := g.store.Target()
	if _, err := g.advance(g.t.Context(), g.key, row, item, f, cfg, commit, nil); err != nil {
		g.t.Fatal(err)
	}
}

func (g *groomFixture) until(done func() bool) {
	g.t.Helper()
	for range 40 {
		if err := g.pass(); err != nil {
			g.t.Fatal(err)
		}
		if done() {
			return
		}
	}
	g.t.Fatalf("grooming did not settle. Writes %v, holds %v", g.api.Writes, g.holds.Posted)
}

func (g *groomFixture) closed() bool { return g.api.Issues[0].State == "CLOSED" }
func (g *groomFixture) held() bool {
	return slices.Contains(g.holds.IssueLabels[issueNumber], issues.ActionNeededLabel)
}

func (g *groomFixture) requestHold(request decisions.HoldRequest) {
	g.t.Helper()
	g.now = g.now.Add(time.Minute)
	for range 10 {
		if _, _, err := g.decisions.Hold(g.t.Context(), request); err != nil {
			g.t.Fatal(err)
		}
		g.now = g.now.Add(time.Minute)
	}
	if !g.held() {
		g.t.Fatal("hold did not set the action-needed label")
	}
}

func (g *groomFixture) checkClosed(want []string) {
	g.t.Helper()
	if !g.closed() || !slices.Equal(g.api.Writes, want) {
		g.t.Fatalf("closed %t, writes %v, want %v", g.closed(), g.api.Writes, want)
	}
	events, err := g.store.Events(g.t.Context(), g.key)
	if err != nil {
		g.t.Fatal(err)
	}
	var groomed, closed int
	for _, e := range events {
		if strings.HasPrefix(e.Cause, "Spike groomed.") {
			groomed++
		}
		if strings.HasPrefix(e.Cause, "issue closed after merge") {
			closed++
			if groomed != 1 {
				g.t.Fatal("closure preceded grooming")
			}
		}
	}
	if groomed != 1 || closed != 1 {
		g.t.Fatalf("history: %+v", events)
	}
	if len(g.api.Comments[issueNumber]) != 1 {
		g.t.Fatalf("closing comments: %+v", g.api.Comments)
	}
}

const secondSpikeFollowup = `{"key":"document-choice","kind":"design","title":"Specify policy","body":"Describe fallback behaviour.\n\n**Done when:** policy is documented.","blocks":[],"after":["1"]}`

// Refuses to release a dependant on an accepted, but unobserved write. The
// second dependant was added after grant and must wait on both follow-ups.
func TestGroomMergedSpikeLinksAndClosesLast(t *testing.T) {
	task := strings.TrimSuffix(spikeFollowUp, "}") + `,"workflow":` + draftWorkflowJSON(t, "restart") + "}"
	g := setupGroom(t, spikeResult(task, secondSpikeFollowup), 0)
	g.api.HideNextLink = true
	g.advanceOnce(g.facts())
	if g.api.HideNextLink {
		g.until(func() bool { return !g.api.HideNextLink })
	}
	if g.closed() || len(g.api.Comments[issueNumber]) != 0 || !slices.Contains(g.api.Writes, "link-101-100") {
		t.Fatal("closed before link read-back")
	}
	g.until(g.closed)
	g.checkClosed([]string{"issue", "issue", "link-101-100", "link-12-100", "link-13-100", "link-13-101", "comment-7", "close-7"})
	for _, n := range []int{12, 13} {
		if !slices.Contains(g.api.Blockers[n], github.IssueRef{Number: issueNumber, Repository: "o/r"}) {
			t.Fatal("original dependency removed")
		}
	}
	if !slices.Contains(g.api.Created[0].Labels, "kind/task") || !slices.Contains(g.api.Created[0].Labels, "area/ui") {
		t.Fatalf("follow-up labels: %v", g.api.Created[0].Labels)
	}
	if !slices.Contains(g.api.Created[0].Labels, "workflow") || !strings.Contains(g.api.Created[0].Body, "worker restart example") ||
		slices.Contains(g.api.Created[1].Labels, "workflow") {
		t.Fatalf("follow-up workflows: %+v", g.api.Created)
	}
	g.checkFiledWorkflow(100, "fix-it", "worker restart example")
	for _, number := range []int{issueNumber, 12, 13, 101} {
		g.checkFiledWorkflow(number, "", "")
	}
	comment := g.api.Comments[issueNumber][0].Body
	for _, want := range []string{"answered", spikeSummary, "docs/spikes/7-question.md", "#12 waits on #100", "#13 waits on #101"} {
		if !strings.Contains(comment, want) {
			t.Errorf("missing %q from %s", want, comment)
		}
	}
}

func TestGroomSpikeAnswersAndHolds(t *testing.T) {
	for _, tc := range []struct {
		name, result string
		hold         bool
		writes       []string
	}{
		{"answered without followups", spikeResult(), false, []string{"comment-7", "close-7"}},
		{"inconclusive with followup", strings.Replace(spikeResult(spikeFollowUp), `"answered"`, `"inconclusive"`, 1), false, []string{"issue", "link-12-100", "link-13-100", "comment-7", "close-7"}},
		{"inconclusive without followups", strings.Replace(spikeResult(), `"answered"`, `"inconclusive"`, 1), true, nil},
		{"missing investigation", "", true, nil},
		{"inconsistent result", strings.Replace(spikeResult(spikeFollowUp), `"blocks":[12]`, `"blocks":[99]`, 1), true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := setupGroom(t, tc.result, 0)
			if tc.hold {
				g.until(g.held)
				if g.closed() || len(g.api.Writes) != 0 {
					t.Fatalf("impossible grooming wrote %v", g.api.Writes)
				}
				if !strings.Contains(g.holds.Posted[issueNumber][0].Body, "spike grooming cannot finish") {
					t.Fatal("missing mechanical statement")
				}
				delete(g.holds.IssueLabels, issueNumber)
				g.until(func() bool { return g.facts().StaleReport })
				if phase, _ := Compute(g.facts()); phase != Ready {
					t.Fatalf("released report phase %s", phase)
				}
			} else {
				g.until(g.closed)
				g.checkClosed(tc.writes)
				if strings.Contains(tc.name, "inconclusive") && !strings.Contains(g.api.Comments[issueNumber][0].Body, "left the question open") {
					t.Fatal("missing inconclusive answer")
				}
			}
		})
	}
}

// The open match is a strong match, with different text. It is one of the
// dependants. Its own edge is skipped, and the later dependant waits on it.
func TestGroomSpikeUsesIntakeDefault(t *testing.T) {
	followup := `{"key":"gateway","kind":"task","title":"Gateway request timeout","body":"**Done when:** HTTP gateway requests stop when the gateway deadline expires.","blocks":[12],"after":[]}`
	g := setupGroom(t, spikeResult(followup), 0)
	g.api.Issues[1].Title = "Gateway request timeout handling"
	g.api.Issues[1].Body = "**Done when:** HTTP gateway requests stop after the gateway deadline expires."
	g.until(g.closed)
	g.checkClosed([]string{"comment-12", "link-13-12", "comment-7", "close-7"})
	if len(g.api.Created) != 0 || len(g.api.Comments[12]) != 1 {
		t.Fatal("strong match did not use duplicate default")
	}
}

func TestGroomSpikeRefusedDependencies(t *testing.T) {
	for _, reason := range []string{"cycle", "refusal", "external"} {
		t.Run(reason, func(t *testing.T) {
			g := setupGroom(t, spikeResult(spikeFollowUp), 0)
			switch reason {
			case "cycle":
				g.api.Blockers[100] = []github.IssueRef{{Number: 12, Repository: "o/r"}}
			case "refusal":
				g.api.RefuseLink = true
			case "external":
				g.api.ExternalDependants = map[int][]github.IssueRef{issueNumber: {{Number: 14, Repository: "other/repo"}}}
			}
			g.until(g.held)
			if g.closed() || len(g.api.Comments[issueNumber]) != 0 {
				t.Fatal("refused link released dependant")
			}
			if !strings.Contains(g.holds.Posted[issueNumber][0].Body, map[string]string{"cycle": "dependency cycle", "refusal": "GitHub refused", "external": "outside this repository"}[reason]) {
				t.Fatalf("hold: %+v", g.holds.Posted)
			}
		})
	}
}

func TestGroomSpikeFilingHoldAndRelease(t *testing.T) {
	g := setupGroom(t, spikeResult(spikeFollowUp, secondSpikeFollowup), 1)
	g.until(g.held)
	if g.closed() || len(g.api.Writes) != 0 {
		t.Fatal("filing refusal released spike")
	}
	delete(g.holds.IssueLabels, issueNumber)
	g.until(func() bool {
		holds, err := decisions.ListHolds(t.Context(), g.store)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(holds, func(h decisions.HoldView) bool { return h.Category == decisions.HoldGrooming })
	})
	if g.facts().StaleReport {
		t.Fatal("filing release made report stale")
	}
	g.until(g.held)
	delete(g.holds.IssueLabels, issueNumber)
	g.until(func() bool { return g.facts().StaleReport })

	// The earlier batch remains refused, but the next investigation can
	// submit one draft under the same key and within the cap.
	g.pr.Number++
	g.pr.Head = strings.Repeat("5", 40)
	g.writer(controlplane.Grant{Role: investigator, SpikeDependants: []controlplane.SpikeDependant{{Number: 12}}}, g.pr.Head, *harnessResult(t, spikeResult(spikeFollowUp)))
	g.pr.MergedAt = time.Now()
	g.until(g.closed)
	g.checkClosed([]string{"issue", "link-12-100", "link-13-100", "comment-7", "close-7"})
}

// A new investigation can reuse a key, but intake must compare its new text
// even if an earlier report filed that key and hit a grooming hold.
func TestGroomSpikeReusedDraftKey(t *testing.T) {
	original := `{"key":"follow-up","kind":"task","title":"Gateway request timeout","body":"**Done when:** HTTP gateway requests stop when the gateway deadline expires.","blocks":[12],"after":[],"workflow":` + draftWorkflowJSON(t, "connect") + "}"
	const revised = `{"key":"follow-up","kind":"design","title":"Choose a database backup schedule","body":"**Done when:** The retention tiers cover hourly snapshots and weekly archives.","blocks":[12],"after":[]}`
	for _, tc := range []struct {
		name, draft string
		closedMatch bool
	}{
		{name: "changed draft", draft: revised},
		{name: "open repeat", draft: original},
		{name: "closed repeat", draft: original, closedMatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := setupGroom(t, spikeResult(original), 0)
			g.api.Blockers[100] = []github.IssueRef{{Number: 12, Repository: "o/r"}}
			g.until(g.held)
			if len(g.api.Created) != 1 || !slices.Equal(g.api.Writes, []string{"issue"}) {
				t.Fatalf("first investigation writes %v", g.api.Writes)
			}
			delete(g.holds.IssueLabels, issueNumber)
			g.until(func() bool { return g.facts().StaleReport })
			delete(g.api.Blockers, 100)
			if tc.closedMatch {
				created := &g.api.Issues[len(g.api.Issues)-1]
				created.State, created.Updated, created.ClosedAt = "CLOSED", g.now, g.now
			}
			g.pr.Number++
			g.pr.Head = strings.Repeat("5", 40)
			g.writer(controlplane.Grant{Role: investigator, SpikeDependants: []controlplane.SpikeDependant{{Number: 12}}}, g.pr.Head, *harnessResult(t, spikeResult(tc.draft)))
			g.pr.MergedAt = time.Now()
			g.reopen()
			g.until(func() bool { return g.closed() || g.held() })
			switch {
			case tc.closedMatch:
				if g.closed() || !slices.Equal(g.api.Writes, []string{"issue"}) {
					t.Fatalf("closed match did not stop filing and keep the spike open: %v", g.api.Writes)
				}
				statements := g.holds.Posted[issueNumber]
				if !strings.Contains(statements[len(statements)-1].Body, "strongly matches closed issue #100 already filed for #7") {
					t.Fatalf("wrong refusal: %+v", statements)
				}
			case tc.draft == revised:
				g.checkClosed([]string{"issue", "issue", "link-12-101", "link-13-101", "comment-7", "close-7"})
				if got := g.api.Created[1]; got.Title != "Choose a database backup schedule" || !strings.Contains(got.Body, "hourly snapshots") {
					t.Fatalf("filed old text instead of the revised draft: %+v", got)
				}
				g.checkFiledWorkflow(100, "follow-up", "worker connect example")
				g.checkFiledWorkflow(101, "", "")
			default:
				g.checkClosed([]string{"issue", "comment-100", "link-12-100", "link-13-100", "comment-7", "close-7"})
			}
		})
	}
}

func TestGroomSpikeUncertainCreateResumesSameBatch(t *testing.T) {
	task := strings.TrimSuffix(spikeFollowUp, "}") + `,"workflow":` + draftWorkflowJSON(t, "restart") + "}"
	g := setupGroom(t, spikeResult(task), 0)
	g.api.IssueOutcomes = []string{"missing"}
	g.until(g.held)
	g.api.Issues = append(g.api.Issues, githubtest.TestIssue{PostedIssue: g.api.Created[0], AuthorID: githubtest.AppID, State: "OPEN"})
	delete(g.holds.IssueLabels, issueNumber)
	g.reopen()
	g.until(g.closed)
	g.checkClosed([]string{"issue", "link-12-100", "link-13-100", "comment-7", "close-7"})
	g.checkFiledWorkflow(100, "fix-it", "worker restart example")
	if g.facts().StaleReport {
		t.Fatal("filing release invalidated report")
	}
}

// A comment POST that never landed must resume after a restart without a hold.
func TestGroomSpikeRetriesMissingClosingComment(t *testing.T) {
	g := setupGroom(t, spikeResult(spikeFollowUp), 0)
	g.api.FailNextComment = true
	g.until(func() bool { return !g.api.FailNextComment })
	writes := []string{"issue", "link-12-100", "link-13-100"}
	if g.closed() || !slices.Equal(g.api.Writes, writes) {
		t.Fatalf("spike closed %t with writes %v before the closing comment", g.closed(), g.api.Writes)
	}
	g.reopen()
	g.until(func() bool { return g.closed() || g.held() })
	g.checkClosed(append(writes, "comment-7", "close-7"))
}

func TestGroomSpikeRestartAfterWrites(t *testing.T) {
	for _, write := range []string{"issue", "parent-100", "link-12-100", "comment-7", "close-7"} {
		t.Run(write, func(t *testing.T) {
			g := setupGroom(t, spikeResult(spikeFollowUp), 0)
			g.seed(9, "Complete the rollout", "**Done when:** The rollout is complete.")
			g.api.Issues[len(g.api.Issues)-1].IssueType = issues.EpicType
			g.api.Parents[issueNumber] = github.IssueRef{Number: 9, Repository: "o/r"}
			db, err := sql.Open("sqlite", g.path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			g.api.AfterWrite = func(observed string) {
				if observed == write {
					table := "work_items"
					if write == "issue" || write == "parent-100" {
						table = "filings"
					}
					if write == "close-7" {
						table = "events"
					}
					operation := "UPDATE"
					if table == "events" {
						operation = "INSERT"
					}
					if _, err := db.Exec(fmt.Sprintf("CREATE TRIGGER lost_save BEFORE %s ON %s BEGIN SELECT RAISE(ABORT, 'lost save'); END", operation, table)); err != nil {
						t.Error(err)
					}
					g.api.AfterWrite = nil
				}
			}
			for range 10 {
				err = g.pass()
				if err != nil {
					break
				}
			}
			if err == nil || !strings.Contains(err.Error(), "lost save") {
				t.Fatalf("expected interrupted checkpoint, got %v", err)
			}
			if _, err := db.Exec("DROP TRIGGER lost_save"); err != nil {
				t.Fatal(err)
			}
			g.reopen()
			if g.closed() {
				// The normal controller's Done rule observes the close on restart.
				g.advanceOnce(g.facts())
			} else {
				g.until(g.closed)
			}
			g.checkClosed([]string{"issue", "parent-100", "link-12-100", "link-13-100", "comment-7", "close-7"})
		})
	}
}

func TestGroomSpikeSelectsMergedWriterThroughRebase(t *testing.T) {
	g := setupGroom(t, spikeResult(spikeFollowUp), 0)
	rebaseHead := strings.Repeat("3", 40)
	g.writer(controlplane.Grant{Role: controlplane.RebaseRole, StartHead: deliveryHead, Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: defaultHead}}}, rebaseHead, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Rebase: &controlplane.RebaseResult{Status: "pushed", Commit: rebaseHead}})
	g.writer(controlplane.Grant{Role: investigator}, strings.Repeat("4", 40), *harnessResult(t, spikeResult(strings.Replace(secondSpikeFollowup, `"after":["1"]`, `"after":[]`, 1))))
	g.pr.Head = rebaseHead
	g.pr.MergedAt = time.Now()
	g.until(g.closed)
	if len(g.api.Created) != 1 || g.api.Created[0].Title != "Fix it" {
		t.Fatalf("filed wrong attempt: %+v", g.api.Created)
	}
}

// A review or queue hold released before merge cannot invalidate the
// investigation even if a rebase writes the eventual merged head afterwards.
func TestGroomSpikeReleaseBeforeMerge(t *testing.T) {
	for _, tc := range []struct {
		category decisions.HoldCategory
		rebase   bool
	}{
		{category: decisions.HoldSpend},
		{category: decisions.HoldMergeSettings, rebase: true},
	} {
		t.Run(string(tc.category), func(t *testing.T) {
			g := setupGroom(t, spikeResult(spikeFollowUp), 0)
			g.pr.Merged, g.pr.MergedAt = false, time.Time{}
			g.requestHold(decisions.HoldRequest{Number: issueNumber, Category: tc.category, Cause: "pre-merge", What: "Work paused before merge."})
			delete(g.holds.IssueLabels, issueNumber)
			g.now = time.Now()
			state, _, err := g.decisions.PollHold(t.Context(), issueNumber, tc.category, "pre-merge")
			if err != nil || state != decisions.Released {
				t.Fatalf("release before merge: %s, %v", state, err)
			}
			if tc.rebase {
				rebaseHead := strings.Repeat("3", 40)
				g.writer(controlplane.Grant{Role: controlplane.RebaseRole, StartHead: g.pr.Head, Inputs: controlplane.LeaseInputs{KindInputs: controlplane.RebaseInputs{Onto: defaultHead}}}, rebaseHead, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Rebase: &controlplane.RebaseResult{Status: "pushed", Commit: rebaseHead}})
				g.pr.Head = rebaseHead
			}
			g.pr.Merged, g.pr.MergedAt = true, time.Now()
			g.until(g.closed)
			g.checkClosed([]string{"issue", "link-12-100", "link-13-100", "comment-7", "close-7"})
			if !strings.Contains(g.api.Comments[issueNumber][0].Body, "/blob/"+g.pr.Head+"/") {
				t.Fatal("closing comment did not link the merged head")
			}
		})
	}
}

// A moved push identifies the investigation, but its result is eligible only
// once settlement has applied it.
func TestGroomSpikeWaitsForSettlement(t *testing.T) {
	g := setupGroom(t, "", 0)
	attempt, err := g.store.GrantAttempt(t.Context(), controlplane.Grant{
		WorkItem:        g.key.ID,
		Runner:          "worker",
		Grace:           time.Hour,
		Role:            investigator,
		WritesBranch:    true,
		Branch:          Branch(issueNumber),
		SpikeDependants: []controlplane.SpikeDependant{{Number: 12}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, move, err := g.store.RecordPush(t.Context(), controlplane.Push{AttemptID: attempt.ID, Number: 1, Kind: controlplane.PushPassing, Commit: deliveryHead}); err != nil || !move {
		t.Fatalf("push: %t, %v", move, err)
	}
	if err := g.store.RecordPushOutcome(t.Context(), attempt.ID, 1, controlplane.PushMoved); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := g.store.EndAttempt(t.Context(), attempt.ID, *harnessResult(t, spikeResult(spikeFollowUp))); err != nil || !ok {
		t.Fatalf("end: %t, %v", ok, err)
	}
	if err := g.pass(); err != nil {
		t.Fatal(err)
	}
	if g.closed() || g.held() || len(g.api.Writes) != 0 {
		t.Fatal("groomed an unsettled report")
	}
	if _, err := g.store.SettleApplied(t.Context(), attempt.ID); err != nil {
		t.Fatal(err)
	}
	g.until(g.closed)
	g.checkClosed([]string{"issue", "link-12-100", "link-13-100", "comment-7", "close-7"})
}

// Releasing a later failed investigation must invalidate even a valid report
// that still happens to be the latest merged pull request.
func TestGroomSpikeReleaseOfLaterFailure(t *testing.T) {
	for _, groomingHeld := range []bool{false, true} {
		t.Run(fmt.Sprintf("grooming held %t", groomingHeld), func(t *testing.T) {
			result := spikeResult(spikeFollowUp)
			if groomingHeld {
				result = strings.Replace(spikeResult(), `"answered"`, `"inconclusive"`, 1)
			}
			g := setupGroom(t, result, 0)
			if groomingHeld {
				g.until(g.held)
			}
			id := g.writer(controlplane.Grant{Role: investigator}, strings.Repeat("4", 40), controlplane.AttemptResult{Outcome: measures.OutcomeFailed})
			request := decisions.HoldRequest{
				Number:   issueNumber,
				Category: decisions.HoldStop,
				Cause:    id,
				Heading:  "Investigation stopped",
				What:     "The investigation failed.",
				Why:      "More guidance is required.",
				Steps:    "Provide guidance.",
			}
			g.requestHold(request)
			if !g.facts().StaleReport {
				t.Fatal("a grant after the merge did not supersede the old report")
			}
			g.advanceOnce(g.facts())
			if len(g.api.Writes) != 0 {
				t.Fatal("groomed through another hold")
			}
			delete(g.holds.IssueLabels, issueNumber)
			g.advanceOnce(g.facts())
			// If grooming was already held, its own hold also needs to notice the
			// shared label's removal, without replaying the now obsolete report.
			if groomingHeld {
				g.advanceOnce(g.facts())
			}
			facts := g.facts()
			phase, _ := Compute(facts)
			if !facts.StaleReport || phase != Ready || nextRole(phase, facts) != investigator {
				t.Fatalf("released investigation has stale report %t, phase %s, role %q", facts.StaleReport, phase, nextRole(phase, facts))
			}
			if len(g.api.Writes) != 0 {
				t.Fatal("replayed the released investigation")
			}
		})
	}
}

func TestGroomSpikeSkipsClosedEndpoints(t *testing.T) {
	g := setupGroom(t, spikeResult(spikeFollowUp, secondSpikeFollowup), 0)
	g.api.Issues[2].State = "CLOSED"
	g.api.IssueOutcomes = []string{"closed"}
	g.until(g.closed)
	g.checkClosed([]string{"issue", "issue", "comment-7", "close-7"})
}

func TestGroomSpikeApprovalAndManualClose(t *testing.T) {
	g := setupGroom(t, spikeResult(spikeFollowUp), 0)
	g.pr.Merged = false
	facts := g.facts()
	facts.Reviews = []Review{{Generation: 2, Head: g.pr.Head, Verdict: review.Approve}}
	facts.ChecksPassed, facts.NitsSettled = true, true
	if phase, _ := Compute(facts); phase == Grooming {
		t.Fatal("approval entered grooming")
	}
	g.advanceOnce(facts)
	if len(g.api.Writes) != 0 {
		t.Fatal("approval filed work before merge")
	}
	g.pr.Merged = true
	g.api.HideNextLink = true
	if err := g.pass(); err != nil {
		t.Fatal(err)
	}
	g.api.Issues[0].State = "CLOSED"
	writes := slices.Clone(g.api.Writes)
	if err := g.pass(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(writes, g.api.Writes) {
		t.Fatal("manual closure did not stop grooming")
	}
}
