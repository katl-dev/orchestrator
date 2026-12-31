package finish_test

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/finish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// movedFileDelivery completes issue 7, a task under epic 40 whose pull request
// merged at head h1, through a real Filer and Publisher.
type movedFileDelivery struct {
	*fixture
	tracker githubtest.GitHub
}

func newMovedFileDelivery(t *testing.T) *movedFileDelivery {
	t.Helper()
	f := newFixture(t, &githubtest.State{Issue: github.Issue{User: github.User{Login: "me"}}, Parent: 40})
	cfg := &config.Config{
		Repo:   "o/r",
		Limits: config.Limits{FiledDrafts: 20},
		Issues: config.Issues{Labels: []string{"kindling"}, SpikeLabel: "kind/spike", DesignLabel: "kind/design"},
	}
	log := slog.New(slog.DiscardHandler)
	trusts := func(login string) bool { return login == "me" }
	f.done.Filer = filing.New(filing.Deps{
		Config:     func() *config.Config { return cfg },
		Log:        log,
		GitHub:     f.gh,
		Repo:       func() string { return f.gh.Repo },
		Store:      f.docs,
		Self:       func() string { return "me" },
		Trusts:     trusts,
		Selects:    func(i github.Issue) bool { return trusts(i.User.Login) },
		Render:     func(login, text string) (string, bool) { return issue.StripMarkers(text), trusts(login) },
		Recorded:   f.gh.Issue,
		OpenPRs:    func(context.Context) (map[int]*github.PR, error) { return nil, nil },
		Display:    f.publisher().Record,
		Wake:       func(int) {},
		ChildLimit: func() int { return 0 },
		LinkWrites: new(atomic.Uint64),
	})
	d := &movedFileDelivery{fixture: f, tracker: githubtest.GitHub{File: f.file}}
	d.tracker.Add(github.Issue{Number: 40, Title: "Epic 40 about unrelated things", Body: "Group of work number 40", Type: &github.IssueType{Name: issue.TypeEpic}})
	return d
}

// merged is the observation of the merged pull request with its follow-ups.
func (d *movedFileDelivery) merged(followUps ...issue.Draft) observe.Observation {
	pr := &github.PR{Number: 70, State: "closed", Merged: true}
	pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), "h1"
	return observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{
		Issue:     d.tracker.State().View(7),
		PR:        pr,
		FollowUps: followUps,
	}}}
}

func (d *movedFileDelivery) complete(o observe.Observation) {
	d.t.Helper()
	if st, err := d.done.Merged(d.t.Context(), o); err != nil || st != nil {
		d.t.Fatal(st, err)
	}
}

func (d *movedFileDelivery) closing() []string {
	return d.tracker.CommentsOn(7, issue.MarkerPrefix(issue.KindClosing))
}

// Rejects filing under the issue or no parent, keying the origin to the issue,
// filing twice on a repeat, closing before the parents are read back, and an
// account that does not name what was filed.
func TestMergedFilesFollowUpsOnceUnderTheIssuesParent(t *testing.T) {
	d := newMovedFileDelivery(t)
	o := d.merged(filingtest.LeaseDraft(), filingtest.TableDraft())
	d.tracker.Edit(func(st *githubtest.State) { st.HideParent = 40 })
	if _, err := d.done.Merged(t.Context(), o); err == nil {
		t.Fatal("completed though no parent could be read back")
	}
	d.want("open", 0)
	d.tracker.Edit(func(st *githubtest.State) { st.HideParent = 0 })

	d.complete(o)
	d.complete(o)

	created := d.tracker.Created()
	if len(created) != 2 || d.tracker.WriteCount("POST issues") != 2 {
		t.Fatalf("filed %+v, want two issues once", created)
	}
	d.want("closed", 1)
	for _, i := range created {
		origin, err := issue.OriginOf(i, func(login string) bool { return login == "me" })
		if err != nil || origin == nil || origin.For != 70 {
			t.Errorf("#%d origin %+v, %v; want the pull request", i.Number, origin, err)
		}
		if p := d.gh.ParentOf(d.tracker.State().View(i.Number)); p != 40 {
			t.Errorf("#%d has parent %d, want 40", i.Number, p)
		}
		if c := d.tracker.CommentsOn(i.Number, ""); len(c) != 0 {
			t.Errorf("#%d was matched by a repeat: %q", i.Number, c)
		}
		if !strings.Contains(d.closing()[0], "#"+strconv.Itoa(i.Number)) {
			t.Errorf("account does not name #%d: %s", i.Number, d.closing()[0])
		}
	}
}

// Rejects leaving the issue open now that the merge does not close it.
func TestMergedWithoutFollowUpsClosesItsIssue(t *testing.T) {
	d := newMovedFileDelivery(t)

	d.complete(d.merged())

	d.want("closed", 1)
	if len(d.tracker.Created()) != 0 || d.tracker.State().View(7).StateReason != "completed" {
		t.Errorf("filed %+v, issue %+v", d.tracker.Created(), d.tracker.State().View(7))
	}
}

// Rejects filing sub-issues of the design issue, linking nothing, and labelling
// anything but the design's new tasks as needing no plan.
func TestMergedDesignFilesSiblingsAndLabelsItsTasks(t *testing.T) {
	d := newMovedFileDelivery(t)
	existing := filingtest.LeaseDraft()
	d.tracker.Add(github.Issue{Number: 50, Title: existing.Title, Body: existing.Body})
	task := filingtest.TableDraft()
	task.Key, task.Title, task.After = "task", "Render the table", []int{2}
	design := filingtest.TableDraft()
	design.Key, design.Title, design.Kind = "decide", "Decide the lease format", issue.DraftDesign
	design.Body = filingtest.FormBody("Decide between a line format and a binary format for stored leases.", "the choice and its reason are in a design.")
	spike := filingtest.BudgetDraft()
	spike.Kind = issue.DraftSpike
	o := d.merged()
	o.PR.Number = 71
	o.Author = config.RoleDesigner
	o.Drafts = &issue.AttemptDrafts{Drafts: []issue.Draft{existing, design, task, spike}}

	d.complete(o)

	labelled := map[string]bool{}
	for _, i := range d.tracker.Created() {
		labelled[i.Title] = i.HasLabel(issue.LabelNoPlan)
		if p := d.gh.ParentOf(d.tracker.State().View(i.Number)); p != 40 {
			t.Errorf("#%d has parent %d, want the design issue's parent", i.Number, p)
		}
	}
	want := map[string]bool{task.Title: true, design.Title: false, spike.Title: false}
	if len(labelled) != len(want) {
		t.Fatalf("filed %v, want %v", labelled, want)
	}
	for title, no := range want {
		if got, ok := labelled[title]; !ok || got != no {
			t.Errorf("%q labelled %t, want %t", title, got, no)
		}
	}
	st := d.tracker.State()
	if st.View(50).HasLabel(issue.LabelNoPlan) {
		t.Error("an existing issue that stands for a draft was relabelled")
	}
	for _, i := range d.tracker.Created() {
		origin, err := issue.OriginOf(i, func(login string) bool { return login == "me" })
		if err != nil || origin == nil || origin.For != 7 {
			t.Errorf("#%d origin %+v, %v; want the design issue", i.Number, origin, err)
		}
		want := 0
		if i.Title == task.Title {
			want = 1
		}
		if len(st.Edges[i.Number]) != want {
			t.Errorf("#%d blocked by %v", i.Number, st.Edges[i.Number])
		}
	}
	d.want("closed", 1)
}

// Rejects labelling a merged task's follow-up as needing no plan.
func TestMergedTaskFollowUpsArePlanned(t *testing.T) {
	d := newMovedFileDelivery(t)

	d.complete(d.merged(filingtest.LeaseDraft()))

	if created := d.tracker.Created(); len(created) != 1 || created[0].HasLabel(issue.LabelNoPlan) {
		t.Errorf("filed %+v, want one task without %s", created, issue.LabelNoPlan)
	}
}

// Rejects raising a filing hold again after its release, and closing a merged
// source without its required dependency.
func TestMergedDependencyRefusalSettles(t *testing.T) {
	d := newMovedFileDelivery(t)
	d.tracker.Add(github.Issue{Number: 10, Title: "Waiting issue"})
	d.tracker.Edit(func(st *githubtest.State) { st.FillBlockers(10, 17) })
	draft := filingtest.LeaseDraft()
	draft.Blocks = []int{10}
	o := d.merged(draft)

	st, err := d.done.Merged(t.Context(), o)
	if err != nil || st == nil || st.Cause != ledger.CauseDrafts {
		t.Fatalf("first refusal = %+v, %v", st, err)
	}
	o.Ledger.Attempts = []ledger.Attempt{
		{Role: ledger.RoleKindling, Outcome: ledger.OutcomeEscalated, Head: "h1", Statement: st},
		{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReleased, Head: "h1"},
	}
	d.complete(o)

	if len(d.appended) != 1 || d.appended[0].Outcome != ledger.OutcomeFilingRefused || d.appended[0].Head != "h1" {
		t.Fatalf("appended = %+v, want the terminal refusal for h1", d.appended)
	}
	d.want("open", 0)
}

// An earlier issue filed under the same slug must not consume a later
// investigation's follow-up, and a retry must keep the new dependant link.
func TestReportOfReopenedSpikeFilesNewFollowUps(t *testing.T) {
	d := newMovedFileDelivery(t)
	d.tracker.Add(github.Issue{Number: 10, Title: "Write an installer"})
	d.tracker.Edit(func(st *githubtest.State) { st.Edges = map[int][]int{10: {7}} })
	report := func(pr int, followup ledger.Followup, earlier ...ledger.Attempt) observe.Observation {
		o := d.merged()
		o.PR.Number = pr
		inv := ledger.Attempt{Answer: "answered", Followups: []ledger.Followup{followup}, Dependants: []int{10}, Started: time.Now()}
		o.Investigation = &inv
		o.Ledger.Attempts = earlier
		return o
	}
	first := ledger.Followup{Key: "measure-cache", Kind: issue.DraftTask, Title: "Measure registry cache eviction", Body: "**Done when:** The cache reports an eviction count.", Blocks: []int{10}}
	if st, err := d.done.Report(t.Context(), report(70, first)); err != nil || st != nil {
		t.Fatal(st, err)
	}
	filed := d.tracker.Created()
	if len(filed) != 1 || !slices.Contains(d.tracker.State().Edges[10], filed[0].Number) {
		t.Fatalf("first report did not file and link: %v, edges %v", filed, d.tracker.State().Edges)
	}
	d.tracker.Edit(func(st *githubtest.State) {
		st.SetIssueState(filed[0].Number, "closed", "completed")
		st.SetIssueState(7, "open", "reopened")
	})
	second := first
	second.Title, second.Body = "Add DNS support to the installer", "**Done when:** The installer resolves internal names."
	o := report(71, second, ledger.Attempt{Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{PR: 70}})
	d.tracker.Edit(func(st *githubtest.State) { st.FailOn = "POST issues/10/dependencies/blocked_by" })
	if _, err := d.done.Report(t.Context(), o); err == nil {
		t.Fatal("failed link was not reported")
	}
	if d.tracker.State().View(7).State != "open" {
		t.Fatal("closed before the link landed")
	}

	if st, err := d.done.Report(t.Context(), o); err != nil || st != nil {
		t.Fatal(st, err)
	}

	filed = d.tracker.Created()
	if len(filed) != 2 || filed[1].Title != second.Title || !slices.Contains(d.tracker.State().Edges[10], filed[1].Number) ||
		d.tracker.State().View(7).State != "closed" || len(d.closing()) != 2 {
		t.Fatalf("second report did not file and link once: filed %v, edges %v", filed, d.tracker.State().Edges)
	}
}

// Reject closing on an accepted but unobserved link, filing duplicates after an
// interrupted write, overlooking a dependant added after the brief, and losing
// the spike's area.
func TestReportVerifiesLinksAndRecoversFiling(t *testing.T) {
	for _, failure := range []string{"hidden link", "interrupted link"} {
		t.Run(failure, func(t *testing.T) {
			d := newMovedFileDelivery(t)
			d.tracker.Add(github.Issue{Number: 10, Title: "Write an installer"})
			d.tracker.Add(github.Issue{Number: 11, Title: "Package a CLI"})
			d.tracker.Edit(func(st *githubtest.State) {
				st.Issue.Labels = []github.Label{{Name: "area/runner"}}
				st.Edges = map[int][]int{10: {7}, 11: {7}}
				if failure == "hidden link" {
					st.HideEdges = 10
				} else {
					st.FailOn = "POST issues/10/dependencies/blocked_by"
				}
			})
			o := d.merged()
			o.Investigation = &ledger.Attempt{
				Answer:     "answered",
				Dependants: []int{10},
				Followups: []ledger.Followup{
					{Key: "measure-cache", Kind: issue.DraftTask, Title: "Measure registry cache eviction", Body: "**Done when:** The cache reports an eviction count.", Blocks: []int{10}},
					{Key: "state-retention", Kind: issue.DraftDesign, Title: "Define retention for journey logs", Body: "**Done when:** The design states how long logs are kept."},
				},
			}

			if _, err := d.done.Report(t.Context(), o); err == nil {
				t.Fatal("the report was closed on a link that is not there")
			}
			d.want("open", 0)
			if len(d.tracker.Created()) != 2 || len(d.appended) != 0 {
				t.Fatalf("after failure, created = %v, appended = %+v", d.tracker.Created(), d.appended)
			}
			d.tracker.Edit(func(st *githubtest.State) { st.HideEdges = 0 })
			if st, err := d.done.Report(t.Context(), o); err != nil || st != nil {
				t.Fatal(st, err)
			}

			created := d.tracker.Created()
			a, b := created[0].Number, created[1].Number
			st := d.tracker.State()
			for n, want := range map[int][]int{10: {7, a}, 11: {7, a, b}} {
				if got := slices.Sorted(slices.Values(st.Edges[n])); !slices.Equal(got, want) {
					t.Errorf("#%d blockers = %v, want %v", n, got, want)
				}
			}
			if d.tracker.WriteCount("POST issues") != 2 || st.View(7).State != "closed" || st.Writes[len(st.Writes)-1] != "PATCH issues/7" {
				t.Errorf("grooming should reuse both filings and close last: %v", st.Writes)
			}
			if len(d.appended) != 1 || d.appended[0].Outcome != ledger.OutcomeGroomed || !slices.Equal(d.appended[0].Filed, []int{a, b}) {
				t.Errorf("appended = %+v, want grooming of #%d and #%d", d.appended, a, b)
			}
			for _, i := range created {
				if !i.HasLabel("area/runner") {
					t.Errorf("follow-up #%d lost the spike's area", i.Number)
				}
			}
		})
	}
}

// A full dependant must keep waiting on the spike, so the refused link holds it.
func TestReportHoldsOnAFullDependant(t *testing.T) {
	d := newMovedFileDelivery(t)
	d.tracker.Add(github.Issue{Number: 10, Title: "Waiting issue"})
	d.tracker.Edit(func(st *githubtest.State) {
		st.FillBlockers(10, 16)
		st.Edges[10] = append(st.Edges[10], 7)
	})
	o := d.merged()
	o.Investigation = &ledger.Attempt{
		Answer:     "answered",
		Dependants: []int{10},
		Followups: []ledger.Followup{
			{Key: "measure-cache", Kind: issue.DraftTask, Title: "Measure registry cache eviction", Body: "**Done when:** The cache reports an eviction count.", Blocks: []int{10}},
		},
	}

	st, err := d.done.Report(t.Context(), o)

	if err != nil || st == nil || st.Cause != ledger.CauseSpike {
		t.Fatalf("statement = %+v, %v; want a spike hold", st, err)
	}
	d.want("open", 0)
	if d.tracker.WriteCount("POST issues/10/dependencies/blocked_by") != 0 || len(d.appended) != 0 {
		t.Errorf("writes %v, appended %+v", d.tracker.State().Writes, d.appended)
	}
}

// Rejects a closing account that omits the evidence, or lets its text mention
// an account.
func TestMetAccountCarriesTheEvidence(t *testing.T) {
	d := newMovedFileDelivery(t)
	o := d.merged()
	o.PR = nil
	o.Ledger.Attempts = []ledger.Attempt{{
		Role:    config.RoleImplementer,
		Outcome: ledger.OutcomeMet,
		Started: time.Now(),
		Met:     &ledger.MetEvidence{Account: "The default branch covers both criteria. See @maintainer.", Refs: []string{"abc123", "a.txt"}},
	}}

	if err := d.done.Met(t.Context(), o); err != nil {
		t.Fatal(err)
	}

	d.want("closed", 1)
	for _, want := range []string{"The implementer found", "The default branch covers both criteria. See @\u200bmaintainer.", "`abc123`", "`a.txt`"} {
		if !strings.Contains(d.closing()[0], want) {
			t.Errorf("closing comment omits %q: %s", want, d.closing()[0])
		}
	}
}

// An old close cannot stand for a later pull request.
func TestMergedAfterAnEarlierMetCloseHasItsOwnAccount(t *testing.T) {
	d := newMovedFileDelivery(t)
	met := d.merged()
	met.PR = nil
	met.Ledger.Attempts = []ledger.Attempt{{Role: config.RolePlanner, Outcome: ledger.OutcomeMet, Started: time.Now(), Met: &ledger.MetEvidence{Account: "Done already."}}}
	if err := d.done.Met(t.Context(), met); err != nil {
		t.Fatal(err)
	}
	d.tracker.Edit(func(st *githubtest.State) { st.SetIssueState(7, "open", "reopened") })

	d.complete(d.merged(filingtest.LeaseDraft()))

	accounts := d.closing()
	if len(accounts) != 2 || !strings.Contains(accounts[0], "already meets") || !strings.Contains(accounts[1], "merged in #70") ||
		len(d.tracker.Created()) != 1 || d.completedRows() != 2 {
		t.Fatalf("later merge did not file and close independently: accounts %q", accounts)
	}
}

// movedFileParents closes parent 7 through a real Publisher and store, with the
// sub-issues the tracker holds.
type movedFileParents struct {
	*fixture
	tracker githubtest.GitHub
	p       *finish.Parents
	selects func(github.Issue) bool
}

type movedFileSubIssues struct{ g githubtest.GitHub }

func (s movedFileSubIssues) ReadSubIssues(_ context.Context, o *observe.Observation) error {
	o.SubIssues = s.g.State().SubIssues[o.Issue.Number]
	return nil
}

func newMovedFileParents(t *testing.T, st *githubtest.State) *movedFileParents {
	t.Helper()
	st.Issue.Type, st.Issue.User.Login = &github.IssueType{Name: issue.TypeEpic}, "me"
	f := newFixture(t, st)
	m := &movedFileParents{fixture: f, tracker: githubtest.GitHub{File: f.file}}
	m.selects = func(i github.Issue) bool { return i.User.Login == "me" }
	m.p = &finish.Parents{
		GitHub:    f.gh,
		Store:     f.docs,
		Reader:    movedFileSubIssues{m.tracker},
		Publisher: f.publisher(),
		Log:       slog.New(slog.DiscardHandler),
		Selects:   func(i github.Issue) bool { return m.selects(i) },
		Trusts:    func(login string) bool { return login == "me" },
		Repo:      func() string { return "o/r" },
		Wake:      func(n int) { f.woken = append(f.woken, n) },
	}
	return m
}

func (m *movedFileParents) close(n int) error {
	m.t.Helper()
	return m.p.Close(m.t.Context(), observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: m.tracker.State().View(n)}}})
}

func (m *movedFileParents) joined() bool {
	m.t.Helper()
	membership, err := m.docs.Membership()
	if err != nil {
		m.t.Fatal(err)
	}
	return membership.Joined[7]
}

// Rejects closing while a sub-issue is open, and a repeat after a failed close
// that comments again.
func TestParentClosesOnceWhenEverySubIssueCompletes(t *testing.T) {
	m := newMovedFileParents(t, &githubtest.State{SubIssues: map[int][]github.Issue{7: {githubtest.SubIssue(8, "open", ""), githubtest.SubIssue(9, "closed", "completed")}}})
	if err := m.close(7); err != nil {
		t.Fatal(err)
	}
	if w := m.tracker.State().Writes; len(w) != 0 || m.joined() {
		t.Fatalf("wrote %q or kept the claim while a sub-issue is open", w)
	}

	m.tracker.Edit(func(st *githubtest.State) {
		st.SubIssues[7] = []github.Issue{githubtest.SubIssue(8, "closed", "completed"), githubtest.SubIssue(9, "closed", "completed")}
		st.FailOn = "close issues/7"
	})
	if err := m.close(7); err == nil {
		t.Fatal("failed close was not reported")
	}
	if err := m.close(7); err != nil {
		t.Fatal(err)
	}

	st := m.tracker.State()
	if !slices.Equal(st.Writes, []string{"POST issues/7/comments", "PATCH issues/7", "PATCH issues/7"}) {
		t.Errorf("writes = %q, want one comment, the failed close and one close", st.Writes)
	}
	body := st.Comments[7][0].Body
	if !strings.Contains(body, "#8") || !strings.Contains(body, "#9") || st.View(7).State != "closed" || st.View(7).StateReason != "completed" {
		t.Errorf("issue %+v, account %q", st.View(7), body)
	}
}

// Rejects the wait on a child closed for any reason, and a close that does not
// queue the parent above.
func TestClosingAParentWakesItsParentForEveryChildReason(t *testing.T) {
	for _, reason := range []string{"completed", "not_planned", "duplicate", ""} {
		t.Run(reason, func(t *testing.T) {
			m := newMovedFileParents(t, &githubtest.State{
				SubIssues: map[int][]github.Issue{7: {githubtest.SubIssue(9, "closed", reason)}},
				Parents:   map[int]int{7: 3},
			})

			if err := m.close(7); err != nil {
				t.Fatal(err)
			}

			if m.tracker.State().View(7).State != "closed" || !slices.Equal(m.woken, []int{3}) {
				t.Fatalf("state %s, woken %v", m.tracker.State().View(7).State, m.woken)
			}
		})
	}
}

// A hold or loss of admission prevents closure even when every child has
// closed, and leaves no claim behind.
func TestParentClosureRespectsHoldAndAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, label, author string
		closes              bool
	}{
		{"admitted", "", "me", true},
		{"held", issue.LabelActionNeeded, "me", false},
		{"unselected", "", "stranger", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMovedFileParents(t, &githubtest.State{SubIssues: map[int][]github.Issue{7: {githubtest.SubIssue(8, "closed", "not_planned")}}})
			m.tracker.Edit(func(st *githubtest.State) {
				st.Issue.User.Login = tc.author
				if tc.label != "" {
					st.Issue.Labels = []github.Label{{Name: tc.label}}
				}
			})

			if err := m.close(7); err != nil {
				t.Fatal(err)
			}

			if closed := m.tracker.State().View(7).State == "closed"; closed != tc.closes || m.joined() {
				t.Fatalf("closed = %t, want %t, claimed %t", closed, tc.closes, m.joined())
			}
		})
	}
}

// Reject a close retry that trusts an earlier all-closed read after its claim
// survived a failed write and a maintainer adds an open child.
func TestParentRefreshesMembershipUnderItsClaim(t *testing.T) {
	m := newMovedFileParents(t, &githubtest.State{SubIssues: map[int][]github.Issue{7: {githubtest.SubIssue(8, "closed", "completed")}}})
	m.tracker.Edit(func(st *githubtest.State) { st.FailOn = "close issues/7" })
	if err := m.close(7); err == nil || !m.joined() {
		t.Fatal("expected a failed close under a claim")
	}
	m.tracker.Edit(func(st *githubtest.State) {
		st.SubIssues[7] = append(st.SubIssues[7], githubtest.SubIssue(9, "open", ""))
	})

	if err := m.close(7); err != nil {
		t.Fatal(err)
	}

	if m.tracker.State().View(7).State != "open" || m.joined() {
		t.Fatal("closed with a newly open member, or kept the claim")
	}
}

// A release acknowledges the unassigned drafts of that head: the issue then
// closes without filing them.
func TestReleasedUnassignedDraftsNoLongerHold(t *testing.T) {
	d := newMovedFileDelivery(t)
	o := d.merged()
	o.UnassignedDrafts = []issue.Draft{filingtest.LeaseDraft()}
	o.Ledger.Attempts = []ledger.Attempt{{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReleased, Head: "h1"}}

	d.complete(o)

	d.want("closed", 1)
	if len(d.tracker.Created()) != 0 {
		t.Errorf("filed unassigned drafts: %+v", d.tracker.Created())
	}
}
