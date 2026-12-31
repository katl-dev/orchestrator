package architecture_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/delivery"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/finish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/architecture"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/recheck"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selection"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/review/ownership"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func TestMain(m *testing.M) {
	if err := gitwstest.IsolateGit(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// script answers a job's turns with results in order.
type script struct {
	results []string
	specs   []jobs.Turn
}

// headFixture is issue 7 and its pull request over a real repository, store and
// tracker, with what reads a head, judges it and files from it wired as the
// loop wires them. A test calls those in turn in place of a pass.
type headFixture struct {
	t    *testing.T
	repo *gitwstest.Repo
	gh   githubtest.GitHub
	cfg  *config.Config
	st   *store.Store
	h    *script

	reader    *observe.Reader
	arch      *architecture.Job
	scoutJob  *scout.Job
	delivery  *delivery.Deliverer
	completer *finish.Completer
	heads     *consolidation.Heads
}

func newHeadFixture(t *testing.T, h *script) *headFixture {
	t.Helper()
	t.Parallel()
	repo := gitwstest.NewRepo(t)
	cfg := &config.Config{
		Repo:     "o/r",
		StateDir: repo.State,
		Limits:   decidetest.Limits,
		Spread:   spread.Defaults(),
		GitHub:   config.GitHub{Trusted: []string{"a", "b"}},
		Self:     config.Self{Paths: []string{"kindling/"}},
		Issues:   config.Issues{Labels: []string{"kindling"}, DesignLabel: "kind/design", SpikeLabel: "kind/spike"},
	}
	cfg.Limits.FiledDrafts = 20
	cfg.Limits.AttemptTimeout.Duration = time.Minute
	open := decidetest.OpenIssue()
	open.ID = 7000
	g, _ := controltest.NewGitHub(t, &githubtest.State{Issue: open})
	g.Origin = repo.Origin
	gh, err := github.New("o/r", githubtest.App(t), g, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	repo.Token = gh.Token
	repo.Commit("main", map[string]string{"flake.lock": "{\"version\":7}\n"}, "fixture lock")

	f := &headFixture{t: t, repo: repo, gh: g, cfg: cfg, st: controltest.OpenStore(t, repo.State), h: h}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	configured := func() *config.Config { return f.cfg }
	self := func() string { return "me" }
	trusts := func(login string) bool { return slices.Contains([]string{"me", "a", "b"}, login) }
	ref := func() string { return "origin/main" }
	branch := func() string { return "main" }
	repoName := func() string { return gh.Repo }
	works := selection.Rules{Config: configured, Trusts: trusts, AwaitsKind: func(github.Issue) bool { return false }}
	text := &facts.Facts{Log: log, GitHub: gh, Repo: repoName, Published: f.st.Published, Trusts: trusts, DefaultRef: ref, Git: repo.WS}
	recorded := observe.Records{GitHub: gh}
	publisher := &publish.Publisher{Store: f.st, GitHub: gh, Log: log, Trusts: trusts, Repo: repoName, DefaultBranch: branch}
	filer := filing.New(filing.Deps{
		Config:     configured,
		Log:        log,
		GitHub:     gh,
		Repo:       repoName,
		Store:      f.st,
		Repository: window.Repository{Store: f.spreadRow()},
		Self:       self,
		Trusts:     trusts,
		Selects:    works.Selects,
		Render:     text.Render,
		Recorded:   recorded.RecordedIssue,
		Display:    publisher.Record,
		Wake:       func(int) {},
		ChildLimit: func() int { return 0 },
		LinkWrites: new(atomic.Uint64),
	})
	f.heads = consolidation.New(configured, ref, log, repo.WS, gh, filer, trusts)
	f.reader = &observe.Reader{
		Config:        configured,
		Log:           log,
		GitHub:        gh,
		Store:         f.st,
		Git:           repo.WS,
		Filer:         filer,
		Publisher:     publisher,
		Consolidation: f.heads,
		Updates:       selfupdate.New(configured, log, repo.WS, ref),
		Facts:         text,
		Recorded:      recorded.RecordedIssue,
		Trusts:        trusts,
		TrustedLogins: func() []string { return []string{"a", "b"} },
		Self:          self,
		DefaultBranch: branch,
		DefaultRef:    ref,
	}
	f.arch = architecture.New(configured, ref, log, judges.New(configured), repo.WS, text, gh, trusts, f.unitRows)
	f.scoutJob = scout.New(configured, ref, repo.WS, text)
	f.delivery = &delivery.Deliverer{Store: f.st, Git: repo.WS, GitHub: gh, Publisher: publisher, Log: log, DefaultBranch: branch}
	f.completer = &finish.Completer{
		GitHub:        gh,
		Store:         f.st,
		Filer:         filer,
		Publisher:     publisher,
		Log:           log,
		Append:        publisher.Append,
		Repo:          repoName,
		DefaultBranch: branch,
	}
	return f
}

func (f *headFixture) spreadRow() store.SpreadRow[window.Document] {
	return store.Spread(f.st, window.NewDocument)
}

func (f *headFixture) windowDoc() window.Document {
	f.t.Helper()
	doc, err := f.spreadRow().Load()
	if err != nil {
		f.t.Fatal(err)
	}
	return doc
}

func (f *headFixture) unitRows() (string, []spread.Signal, func(spread.Key) int, bool, error) {
	doc := f.windowDoc()
	units, issueOf, found := doc.UnitRows(f.cfg.Architecture)
	return doc.Cursor, units, issueOf, found, nil
}

// headContext lends a job a worktree of a real head with no development shell.
type headContext struct {
	*jobstest.Context
	f *headFixture
}

type headTree struct {
	*jobstest.Tree
	dir string
}

func (w headTree) Dir() string { return w.dir }

func (c headContext) Open(ctx context.Context, rev string) (jobs.Work, error) {
	if err := c.f.repo.WS.Sync(ctx); err != nil {
		return nil, err
	}
	dir, err := c.f.repo.WS.Checkout(ctx, 7, rev)
	if err != nil {
		return nil, err
	}
	return headTree{&jobstest.Tree{}, dir}, nil
}

func (c headContext) WithSlot(_ context.Context, fn func(jobs.Slot) error) error { return fn(c) }

func (c headContext) Ask(_ context.Context, _ jobs.Work, _ *ledger.Attempt, turn jobs.Turn) (jobs.Reply, error) {
	n := len(c.f.h.specs)
	c.f.h.specs = append(c.f.h.specs, turn)
	if n >= len(c.f.h.results) {
		return jobs.Reply{}, fmt.Errorf("run %d is not scripted", n+1)
	}
	return jobs.Reply{Result: []byte(c.f.h.results[n]), Session: "s1"}, nil
}

func (f *headFixture) run(ctx context.Context, job jobs.Job, o observe.Observation) error {
	update, err := job.Run(ctx, headContext{&jobstest.Context{}, f}, o.Snapshot)
	if update == nil {
		return err
	}
	if err != nil {
		return err
	}
	return f.delivery.Apply(ctx, 7, nil, update)
}

func (f *headFixture) judge(ctx context.Context, o observe.Observation) error {
	roles := maps.Clone(f.cfg.Roles)
	if roles == nil {
		roles = map[string]config.RoleSpec{}
	}
	roles[config.RoleArchitecture] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.cfg.Roles = roles
	return f.run(ctx, f.arch, o)
}

func (f *headFixture) scout(ctx context.Context, act decide.Action, o observe.Observation) error {
	return f.run(ctx, f.scoutJob.With(*decidetest.ScoutOf(act.Job)), o)
}

func (f *headFixture) read() observe.Observation {
	f.t.Helper()
	o, err := f.reader.Read(context.Background(), 7)
	if err != nil {
		f.t.Fatal(err)
	}
	return o
}

func (f *headFixture) derive(o observe.Observation) decide.Action {
	c := decide.Cascade{Jobs: decide.Jobs{
		Scout:      &scout.Job{},
		ArchReview: &architecture.Job{},
		Review:     &reviewjob.Job{},
		Recheck:    &recheck.Job{},
	}}
	c.Rules = decide.RulesFrom(f.cfg, "main")
	c.Rules.NoRequirementJudge, c.Rules.NoDiagnoser = false, false
	return c.Derive(o.Facts)
}

func (f *headFixture) next() decide.Action {
	f.t.Helper()
	return f.derive(f.read())
}

// finish files what a merged pull request leaves and closes its issue, as the
// pass does.
func (f *headFixture) finish() error {
	ctx := context.Background()
	o, err := f.reader.Read(ctx, 7)
	if err != nil {
		return err
	}
	if f.derive(o).Kind != decide.ActFileDrafts {
		return nil
	}
	held, err := f.completer.Merged(ctx, o)
	if held != nil {
		f.t.Fatalf("filing held: %+v", held)
	}
	return err
}

func (f *headFixture) must() {
	f.t.Helper()
	if err := f.finish(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *headFixture) configure(edit func(*config.Config)) { edit(f.cfg) }
func (f *headFixture) state() *githubtest.State            { return f.gh.State() }
func (f *headFixture) edit(change func(*githubtest.State)) { f.gh.Edit(change) }
func (f *headFixture) add(i github.Issue)                  { f.gh.Add(i) }
func (f *headFixture) created() []github.Issue             { return f.gh.Created() }
func (f *headFixture) writes(route string) int             { return f.gh.WriteCount(route) }
func (f *headFixture) commentsOn(n int, text string) []string {
	return f.gh.CommentsOn(n, text)
}

func (f *headFixture) document() issue.Document {
	f.t.Helper()
	return controltest.Load(f.t, f.st, 7)
}

func (f *headFixture) ledger() []ledger.Attempt {
	f.t.Helper()
	return f.document().Ledger.Attempts
}

func (f *headFixture) lastAttempt(role string) ledger.Attempt {
	f.t.Helper()
	for _, a := range slices.Backward(f.ledger()) {
		if a.Role == role {
			return a
		}
	}
	f.t.Fatalf("no %s attempt", role)
	return ledger.Attempt{}
}

func (f *headFixture) record(attempts ...ledger.Attempt) {
	f.t.Helper()
	controltest.Record(f.t, f.st, 7, attempts...)
}

func (f *headFixture) reopenStore() {
	f.t.Helper()
	controltest.RestartStore(f.t, f.st, "o/r", slog.New(slog.DiscardHandler))
}

func (f *headFixture) statements() []string {
	var found []string
	for _, c := range f.state().Comments[7] {
		if strings.Contains(c.Body, issue.MarkerPrefix(issue.KindStatement)) {
			found = append(found, c.Body)
		}
	}
	return found
}

const (
	decisionBranch     = "kindling/issue-7"
	unitContextHeading = "\n## Units gaining code files\n"
)

// scoutResult is what a scout answers with.
type scoutResult struct {
	Searched   []string          `json:"searched"`
	Candidates []issue.Candidate `json:"candidates"`
}

// archResult is what an architectural review answers with.
type archResult struct {
	Status        string               `json:"status"`
	Summary       string               `json:"summary"`
	More          string               `json:"more"`
	Instances     []ledger.Instance    `json:"instances"`
	SpreadAnswers []roles.SpreadAnswer `json:"spread_answers"`
}

func repairInstance(in ledger.Instance, literal string) ledger.Instance {
	in.Repair = &roles.OwnershipRepair{
		Question:      in.What,
		OwnerPath:     in.Added.Path,
		Definition:    "func projectName(",
		Retire:        []roles.RepairRetirement{{Path: in.Existing[0].Path, Literal: literal}},
		Callers:       []roles.RepairCaller{{Path: in.Existing[0].Path, Name: "status"}},
		Preserve:      "Status displays the current name.",
		Compatibility: "none",
	}
	return in
}

// scouted stores a report as the scout's update does.
//
// Deliberate duplication: scouted in jobs/scout and in control's tests store
// the same. Join them if these tests can run the scout instead.
type scouted struct {
	pr     int
	report issue.ScoutReport
	rec    ledger.Attempt
}

func (r scouted) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	d.EditPR(r.pr, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Scouts, r.report, r.pr, issue.KeyMarker(issue.KindScout, ledger.TimeKey(r.report.Started)), "scout report")
	})
	return nil
}

func duplicateCandidate() issue.Candidate {
	return issue.Candidate{
		Added: issue.Range{Path: "b.go", Line: 3, Lines: 1},
		Does:  "resolve the repository name",
		Sites: []issue.Site{{
			At:      issue.Range{Path: "a.go", Line: 3, Lines: 1},
			Does:    "resolve the repository name",
			Used:    "used by status",
			Differs: "same name from the same input",
		}},
	}
}

// A scout that only compares added definitions would miss this recovery
// route. The architecture judgment must reach correctness without a fix round.
func TestArchitectureChallengesClaimedRecoveryOwner(t *testing.T) {
	ctx := context.Background()
	h := &script{}
	f := newHeadFixture(t, h)
	f.cfg.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1, Marker: "Deliberate duplication:"}
	f.cfg.Roles = map[string]config.RoleSpec{config.RoleScout: {Profiles: []string{"two/c/low"}}}
	f.cfg.Models = map[string]config.Model{"two/c": {ID: "review"}}
	base := f.repo.Commit("main", map[string]string{
		"select.go": "package fixture\n\nfunc boundDisk() string { return \"bound\" }\n",
		"resume.go": "package fixture\n\nfunc resume() string { return \"redetected\" }\n",
	}, "existing install and recovery routes")
	head := f.repo.Commit(decisionBranch, map[string]string{
		"dispatch.go": "package fixture\n\nfunc boot() string { return resume() }\n",
	}, "dispatch boot into the existing recovery route")
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.Head.Ref = decisionBranch
	})

	change := roles.BehaviourChange
	planOwners := roles.DecisionOwners{
		Change: &change,
		Owners: []roles.OwnerRow{{
			Question: "Which disk receives the write?",
			Owner:    "select.go boundDisk",
			Route:    "install -> boundDisk",
			Agree:    "retry",
			Varies:   "device name",
		}},
	}
	planText, err := planOwners.PlanSection()
	if err != nil {
		t.Fatal(err)
	}
	plan := issue.Plan{Started: decidetest.PlanStarted, Text: planText, Owners: &planOwners}
	_, err = f.st.Update(7, func(d *issue.Document) bool {
		issue.AddRecord(&d.Plans, plan, 7, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(plan.Started)), plan.Text)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	author := decidetest.Implemented(head, 0)
	author.Ownership = &ledger.OwnershipAccount{
		DecisionOwners: roles.DecisionOwners{
			Change: &change,
			Owners: []roles.OwnerRow{{
				Question: "Which disk receives the write?",
				Owner:    "select.go boundDisk",
				Route:    "boot enters recovery",
				Agree:    "install and boot",
				Varies:   "device name",
			}},
		},
		Repairs: []ledger.RepairEvidence{{
			OwnershipRepair: roles.OwnershipRepair{Question: "Which mount operation is retained?"},
			Observed:        ownership.RepairVerification{SourceRevision: base, Revision: head, Status: ownership.RepairPassed},
		}},
	}
	f.record(author)
	added := issue.Range{Path: "dispatch.go", Line: 3, Lines: 1}
	old := issue.Range{Path: "resume.go", Line: 3, Lines: 1}
	repair := &roles.OwnershipRepair{
		Question:      "Which disk receives the write?",
		OwnerPath:     "select.go",
		Definition:    "func boundDisk(",
		Retire:        []roles.RepairRetirement{{Path: "resume.go", Literal: "return \"redetected\""}},
		Callers:       []roles.RepairCaller{{Path: "resume.go", Name: "resume"}},
		Preserve:      "Recovery writes to the original disk after a device rename.",
		Compatibility: "Keep resume callable.",
	}
	in := ledger.Instance{
		What:       "Select the bound disk on recovery",
		Added:      ledger.Location{Path: added.Path, Line: added.Line},
		Existing:   []ledger.Location{{Path: old.Path, Line: old.Line}},
		Relation:   "duplicate",
		Risk:       "present",
		Divergence: "After a device rename, recovery writes to the redetected disk.",
		Cost:       "Route resume through boundDisk.",
		Reason:     "The binding must survive recovery.",
		Repair:     repair,
		Decision:   ledger.DecisionIssue,
	}
	tooLarge := jobstest.JSON(archResult{Status: "judged", Instances: []ledger.Instance{in}})
	in.Decision = ledger.DecisionConsolidate
	report := scoutResult{
		Searched: []string{"bound disk", "resume"},
		Candidates: []issue.Candidate{{
			Added: added,
			Does:  "dispatch a boot to recovery",
			Sites: []issue.Site{{At: old, Does: "redetect the disk", Used: "boot recovery", Differs: "ignores the installed binding"}},
		}},
	}
	h.results = []string{
		jobstest.JSON(report),
		tooLarge,
		jobstest.JSON(archResult{Status: "judged", Instances: []ledger.Instance{in}}),
	}
	o := f.read()
	if act := f.derive(o); act.Kind != decide.ActScout {
		t.Fatalf("first action = %s, want scout", act.Kind)
	} else if err := f.scout(ctx, act, o); err != nil {
		t.Fatal(err)
	}
	o = f.read()
	if act := f.derive(o); act.Kind != decide.ActArchReview {
		t.Fatalf("after scouting: %s, want architecture review", act.Kind)
	}
	if err := f.judge(ctx, o); err != nil {
		t.Fatal(err)
	}
	for _, turn := range h.specs[:2] {
		for _, want := range []string{"install -> boundDisk", "boot enters recovery", base, "Which mount operation is retained?"} {
			if !strings.Contains(turn.Text, want) {
				t.Errorf("brief is missing %q", want)
			}
		}
	}
	if !strings.Contains(h.specs[1].Text, "func resume() string") ||
		!strings.Contains(h.specs[2].Text, "production path count requires consolidate") {
		t.Fatalf("the unchanged route or the size refusal is missing: %+v", h.specs)
	}
	if last := f.lastAttempt(config.RoleArchitecture); !last.ArchJudgment() ||
		len(last.Instances) != 1 || !reflect.DeepEqual(last.Instances[0], in) {
		t.Fatalf("judgment = %+v, want checked consolidation", last)
	}
	if act := f.next(); act.Kind != decide.ActReview {
		t.Fatalf("after judgment: %s, want correctness review", act.Kind)
	}
}

// Reject requiring the architecture reviewer to answer every scout candidate
// after one answer or none.
func TestArchitectureAcceptsOmittedInstances(t *testing.T) {
	for _, name := range []string{"one omitted", "all omitted"} {
		t.Run(name, func(t *testing.T) {
			instances := []ledger.Instance{}
			if name == "one omitted" {
				instances = append(instances, repairInstance(decidetest.DuplicateInstance(), "func name("))
			}
			const summary = "The review considered both callers."
			h := &script{results: []string{
				jobstest.JSON(archResult{Status: "judged", Summary: summary, Instances: instances}),
			}}
			f := newHeadFixture(t, h)
			f.cfg.Models = map[string]config.Model{"two/c": {ID: "review"}}
			f.repo.Commit("main", map[string]string{"a.go": "package fixture\n\nfunc name() {}\n"}, "name lookup")
			const branch = "kindling/issue-7"
			head := f.repo.Commit(branch, map[string]string{"b.go": "package fixture\n\nfunc appName() {}\nfunc stationName() {}\n"}, "add callers")
			f.edit(func(st *githubtest.State) {
				st.PR = githubtest.OpenPR(head, true)
				st.PR.Head.Ref = branch
			})
			f.record(decidetest.Implemented(head, 0))
			first, second := duplicateCandidate(), duplicateCandidate()
			second.Added.Line = 4
			second.Does = "resolve the station label"
			ctx := context.Background()
			o, err := f.reader.Read(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			o.ScoutReport = &issue.ScoutReport{Head: head, Candidates: []issue.Candidate{first, second}}
			if err := f.judge(ctx, o); err != nil {
				t.Fatal(err)
			}
			a := f.lastAttempt(config.RoleArchitecture)
			if len(h.specs) != 1 || a.Outcome != ledger.OutcomeStructured || a.Candidates != 2 || len(a.Instances) != len(instances) {
				t.Fatalf("recorded %+v after %d launches, want one accepted judgment", a, len(h.specs))
			}
		})
	}
}

// Losing the old commit must neither drop a stored finding about surviving
// code nor prevent the issue closing on an unrecoverable legacy judgment.
func TestArchitecturalFollowUpsSurviveMissingJudgedHead(t *testing.T) {
	f := newHeadFixture(t, &script{})
	const branch = "kindling/issue-7"
	const kept = "// Keep this resolver"
	f.repo.Commit("main", map[string]string{"a.go": "package fixture\n"}, "existing resolver")
	old := f.repo.Commit("abandoned", map[string]string{"b.go": "package fixture\n// Removed\n" + kept + "\n"}, "unrebased head")
	ancestor := f.repo.Commit(branch, map[string]string{"c.go": "package fixture\n// Observer\n"}, "judged ancestor of merged head")
	head := f.repo.Commit(branch, map[string]string{"b.go": "package fixture\n" + kept + "\n"}, "rebased head")
	f.repo.Run(f.repo.Origin, "branch", "-D", "abandoned")
	f.repo.Run(f.repo.Origin, "update-ref", "refs/pull/70/head", head)
	f.repo.Run(f.repo.Origin, "branch", "-D", branch)
	if f.repo.WS.HasCommit(context.Background(), old) || f.repo.WS.HasCommit(context.Background(), head) {
		t.Fatal("the fixture mirror already has a head")
	}
	legacy := decidetest.DuplicateInstance()
	legacy.Decision = ledger.DecisionLeave
	removed := decidetest.DuplicateInstance()
	removed.What, removed.Added.Line = "Join the obsolete collector", 2
	in := decidetest.DuplicateInstance()
	recovered := decidetest.DuplicateInstance()
	recovered.Added = ledger.Location{Path: "c.go", Line: 2}
	recovered.What = "Share queue observation"
	f.record(
		ledger.Attempt{Role: config.RoleArchitecture, Head: old, Started: decidetest.PlanStarted, Outcome: ledger.OutcomeRestructure, Instances: []ledger.Instance{legacy}},
		ledger.Attempt{
			Role:        config.RoleArchitecture,
			Head:        old,
			Started:     decidetest.PlanStarted.Add(time.Minute),
			Outcome:     ledger.OutcomeStructured,
			Instances:   []ledger.Instance{in, removed},
			JudgedLines: []string{kept, "// Removed"},
		},
		ledger.Attempt{Role: config.RoleArchitecture, Head: ancestor, Started: decidetest.PlanStarted.Add(2 * time.Minute), Outcome: ledger.OutcomeRestructure, Instances: []ledger.Instance{recovered}},
		decidetest.Implemented(head, 1),
	)
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.State, st.PR.Merged, st.PR.Head.Ref = "closed", true, branch
	})
	f.must()
	f.must()
	if filed := f.created(); len(filed) != 2 || filed[0].Title != in.What || filed[1].Title != recovered.What || f.state().Issue.State != "closed" {
		t.Fatalf("filed %+v, issue %s, want both surviving findings and a closed issue", filed, f.state().Issue.State)
	}
}

// Reject a generated title that holds the entire batch, a GitHub body larger
// than the limit, and a match comment that loses the sites.
func TestArchitecturalDraftsFitFilingAndNameSitesOnMatches(t *testing.T) {
	for _, match := range []bool{false, true} {
		name := "create"
		if match {
			name = "match"
		}
		t.Run(name, func(t *testing.T) {
			f := newHeadFixture(t, &script{})
			head := f.approvedPR(func(dir string) {
				if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package fixture\n\n// Added\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			})
			author := f.ledger()[0]
			in := decidetest.DuplicateInstance()
			in.What = "resolve\x1bthe repository name"
			in.Divergence = "A renamed repository still shows its old name. " + strings.Repeat("@word ", 15000)
			f.record(author, ledger.Attempt{Role: config.RoleArchitecture, Head: head, Started: decidetest.PlanStarted, Outcome: ledger.OutcomeStructured, Instances: []ledger.Instance{in}})
			controltest.PostDrafts(t, f.st, f.gh, 7, author.Started, filingtest.LeaseDraft())
			f.edit(func(st *githubtest.State) { st.PR.State, st.PR.Merged = "closed", true })
			if match {
				o, err := f.reader.Read(context.Background(), 7)
				if err != nil || len(o.ArchFollowUps) != 1 {
					t.Fatalf("observe = %v, architecture drafts = %+v", err, o.ArchFollowUps)
				}
				d := o.ArchFollowUps[0]
				f.add(github.Issue{Number: 41, Title: d.Title, Body: d.Body})
			}
			f.must()
			f.must()
			wantCreated := 2
			if match {
				wantCreated = 1
				comments := f.commentsOn(41, issue.MarkerPrefix(issue.KindDraft))
				if len(comments) != 1 || !strings.Contains(comments[0], "a.go:3") || !strings.Contains(comments[0], "b.go:3") {
					t.Fatalf("match comments lack the sites: %q", comments)
				}
			} else {
				for _, ghIssue := range f.created() {
					if ghIssue.Title == "resolve the repository name" {
						if len(ghIssue.Body) > issue.MaxCommentBody || !strings.Contains(ghIssue.Body, in.Cost) ||
							!strings.Contains(ghIssue.Body, in.Reason) || !strings.Contains(issue.DoneWhen(ghIssue.Body), "b.go:3") {
							t.Errorf("body has %d bytes, want bounded divergence and remaining evidence with sites", len(ghIssue.Body))
						}
					} else if ghIssue.Title != filingtest.LeaseDraft().Title {
						t.Errorf("unexpected title %q", ghIssue.Title)
					}
				}
			}
			if got := f.statements(); len(got) != 0 {
				t.Fatalf("statements = %q, want none", got)
			}
			if len(f.created()) != wantCreated || f.state().Issue.State != "closed" {
				t.Fatalf("created %d issues, issue %s, statements %q", len(f.created()), f.state().Issue.State, f.statements())
			}
		})
	}
}

// Reject filing all judgments, filing only the final judgment, or filing the
// same draft again when closing the issue takes more than one pass.
func TestArchitecturalFollowUpsAreFiledOnceAtMerge(t *testing.T) {
	f := newHeadFixture(t, &script{})
	controltest.AddEpic(f.gh, 40)
	f.edit(func(st *githubtest.State) { st.Parent = 40 })
	const branch = "kindling/issue-7"
	f.repo.Commit("main", map[string]string{
		"kindling/owners.go": "package fixture\n// Existing name resolver\n",
		"owners.go":          "package fixture\n// Existing display formatter\n",
	}, "existing sites")
	earlier := f.repo.Commit(branch, map[string]string{
		"b.go": "package fixture\n// Removed line\n// Settled line\n// Kept line\n",
	}, "earlier duplicates")
	head := f.repo.Commit(branch, map[string]string{
		"b.go": "package fixture\n// Settled line\n\t// Kept line\n// New name resolver\n// New display formatter\n// Leave this line\n",
	}, "replace and add sites")
	// Only the earlier head is in the mirror when the merged PR reaches observe.
	// Fetch it first by putting the earlier head at a separate local ref.
	f.repo.Run(f.repo.Origin, "branch", "earlier", earlier)
	f.repo.Run(f.repo.WS.Mirror(), "fetch", "-q", "origin", "earlier")

	instance := func(line int, title, decision, other string) ledger.Instance {
		in := decidetest.DuplicateInstance()
		in.Added.Line, in.What, in.Decision = line, title, decision
		in.Existing = []ledger.Location{{Path: other, Line: 2}}
		return in
	}
	f.record(
		ledger.Attempt{
			Role:    config.RoleArchitecture,
			Head:    earlier,
			Started: decidetest.PlanStarted,
			Outcome: ledger.OutcomeRestructure,
			Instances: []ledger.Instance{
				instance(2, "Removed collector merge", ledger.DecisionConsolidate, "owners.go"),
				instance(3, "Settled queue refresh", ledger.DecisionConsolidate, "owners.go"),
				instance(4, "Join the lease expiry checks", ledger.DecisionIssue, "owners.go"),
			},
		},
		decidetest.Implemented(head, 1),
		ledger.Attempt{
			Role:    config.RoleArchitecture,
			Head:    head,
			Started: decidetest.PlanStarted.Add(time.Minute),
			Outcome: ledger.OutcomeStructured,
			Instances: []ledger.Instance{
				instance(2, "Keep queue refresh separate", ledger.DecisionLeave, "owners.go"),
				instance(4, "Reuse the existing name resolver", ledger.DecisionConsolidate, "kindling/owners.go"),
				instance(5, "Share the display formatting", ledger.DecisionIssue, "owners.go"),
				instance(6, "Keep the status output separate", ledger.DecisionLeave, "owners.go"),
			},
		},
	)
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.State, st.PR.Merged, st.PR.Head.Ref = "closed", true, branch
		st.HideParent = 40
	})
	if err := f.finish(); err == nil || f.state().Issue.State != "open" || len(f.created()) != 3 {
		t.Fatalf("first filing should create three issues and stop before closing: %v, issues %+v", err, f.created())
	}
	f.edit(func(st *githubtest.State) { st.HideParent = 0 })
	f.must()
	f.must()

	want := map[string][]string{
		"Join the lease expiry checks":     {issue.ShortSHA(earlier), "b.go:4", "owners.go:2"},
		"Reuse the existing name resolver": {issue.ShortSHA(head), "b.go:4", "kindling/owners.go:2"},
		"Share the display formatting":     {issue.ShortSHA(head), "b.go:5", "owners.go:2"},
	}
	keys := map[string]bool{}
	for _, i := range f.created() {
		evidence, ok := want[i.Title]
		if !ok {
			t.Errorf("unexpected follow-up %q", i.Title)
			continue
		}
		delete(want, i.Title)
		option := ""
		if i.Title == "Reuse the existing name resolver" {
			option = "p1"
		}
		githubtest.AssertPriority(t, i, option)
		for _, text := range append(evidence, "**Done when:**", "duplicate, present risk", "Divergence", "Cost", "Both callers need the current name.") {
			if !strings.Contains(i.Body, text) {
				t.Errorf("%q lacks %q in its body", i.Title, text)
			}
		}
		origin, err := issue.OriginOf(i, trustedAuthor)
		if err != nil || origin == nil || origin.For != 70 || !strings.HasPrefix(origin.Key, "architecture-") || keys[origin.Key] {
			t.Errorf("%q origin = %+v, %v, want a unique architecture key for PR 70", i.Title, origin, err)
		} else {
			keys[origin.Key] = true
		}
		if len(f.commentsOn(i.Number, "")) != 0 {
			t.Errorf("%q got a repeat filing comment", i.Title)
		}
	}
	if len(want) != 0 || f.writes("POST issues") != 3 || f.state().Issue.State != "closed" {
		t.Errorf("unfiled = %v, writes = %q, issue = %s", want, f.state().Writes, f.state().Issue.State)
	}
}

// Only successful reports in scope settle earlier decisions, and a later
// successful fix with nothing to report must not erase a previous report.
func TestReportedConsolidationsAffectFilingAtMerge(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		failed, later, stale bool
	}{
		{name: "reports accumulate"},
		{name: "later judgment supersedes the report", later: true},
		{name: "failed report settles nothing", failed: true},
		{name: "report from another plan settles nothing", stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHeadFixture(t, &script{})
			f.repo.Commit("main", map[string]string{"a.go": "package fixture\n\nfunc name() {}\n"}, "existing resolver")
			const branch = "kindling/issue-7"
			const aLine = "// Duplicate name resolver"
			const bLine = "// Duplicate display formatter"
			const retained = "package fixture\n\n" + aLine + "\n" + bLine + "\n"
			judged := f.repo.Commit(branch, map[string]string{"b.go": retained}, "judged head")
			fixed := f.repo.Commit(branch, map[string]string{"b.go": retained + "// First fix\n"}, "first fix")
			head := f.repo.Commit(branch, map[string]string{"b.go": retained + "// First fix\n// Second fix\n"}, "second fix")
			a, b := decidetest.DuplicateInstance(), decidetest.DuplicateInstance()
			b.Added.Line, b.What = 4, "Share the formatter"
			first := decidetest.Implemented(fixed, 0)
			first.Consolidated = []string{consolidation.Key("b.go\x00"+aLine, a.What), "architecture-unknown"}
			if tc.failed {
				first.Outcome = ledger.OutcomeFailed
			}
			if tc.stale {
				first.PlanStarted = decidetest.PlanStarted
			}
			second := decidetest.Implemented(head, 0)
			second.Consolidated = []string{}
			attempts := []ledger.Attempt{
				{
					Role:        config.RoleArchitecture,
					Head:        judged,
					Outcome:     ledger.OutcomeStructured,
					PR:          70,
					Instances:   []ledger.Instance{a, b},
					JudgedLines: []string{aLine, bLine},
				},
				first,
				second,
			}
			want := []string{b.What}
			if tc.later {
				attempts = append(attempts, ledger.Attempt{
					Role:        config.RoleArchitecture,
					Head:        head,
					Outcome:     ledger.OutcomeStructured,
					PR:          70,
					Instances:   []ledger.Instance{a},
					JudgedLines: []string{aLine},
				})
			}
			if tc.failed || tc.later || tc.stale {
				want = append(want, a.What)
			}
			f.record(attempts...)
			f.edit(func(st *githubtest.State) {
				st.PR = githubtest.OpenPR(head, true)
				st.PR.State, st.PR.Merged, st.PR.Head.Ref = "closed", true, branch
			})
			f.must()
			f.must()
			var got []string
			for _, ghIssue := range f.created() {
				got = append(got, ghIssue.Title)
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) || f.writes("POST issues") != len(want) || f.state().Issue.State != "closed" {
				t.Fatalf("filed %q, want %q once and the source issue closed", got, want)
			}
		})
	}
}

// A second report supplements the first after more, even when the wider search
// finds nothing.
func TestArchitecturalReviewAfterScoutRerun(t *testing.T) {
	for _, tt := range []struct {
		name  string
		found bool
	}{
		{"more finds a second candidate", true},
		{"more finds nothing", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			first, second := duplicateCandidate(), duplicateCandidate()
			second.Added.Line = 4
			second.Sites[0].At.Path = "c.go"
			second.Does = "resolve the display name"
			firstDecision, secondDecision := decidetest.DuplicateInstance(), decidetest.DuplicateInstance()
			secondDecision.Added.Line = 4
			secondDecision.Existing[0].Path = "c.go"
			secondDecision.What = second.Does
			search := scoutResult{Searched: []string{"display name"}}
			if tt.found {
				search.Candidates = []issue.Candidate{second}
			}
			decisions := []ledger.Instance{repairInstance(firstDecision, "func repoName(")}
			if tt.found {
				decisions = append(decisions, repairInstance(secondDecision, "func displayName("))
			}

			h := &script{results: []string{
				jobstest.JSON(search),
				jobstest.JSON(archResult{Status: "judged", Summary: "Reuse the existing resolvers.", Instances: decisions}),
			}}
			f := newHeadFixture(t, h)
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1, Marker: "Deliberate duplication:"}
			})
			f.configure(func(c *config.Config) {
				c.Roles = map[string]config.RoleSpec{config.RoleScout: {Profiles: []string{"two/c/low", "two/c/medium"}}}
			})
			f.configure(func(c *config.Config) { c.Models = map[string]config.Model{"two/c": {ID: "review", Family: "review"}} })
			f.repo.Commit("main", map[string]string{
				"a.go": "package example\n\nfunc repoName() string { return \"repo\" }\n// Deliberate duplication: see b.go.\n",
				"c.go": "package example\n\nfunc displayName() string { return \"display\" }\n",
			}, "existing resolvers")
			head := f.repo.Commit("kindling/issue-7", map[string]string{
				"b.go": "package example\n\nfunc projectName() string { return \"repo\" }\nfunc label() string { return \"display\" }\n// Deliberate duplication: see a.go.\n",
			}, "add similar resolvers")
			f.edit(func(st *githubtest.State) {
				st.PR = githubtest.OpenPR(head, true)
				st.PR.Head.Ref = "kindling/issue-7"
			})

			initial := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(head), decidetest.WithStarted(decidetest.PlanStarted))
			initial.Trigger = issue.ScoutAdded
			initial.Candidates = 1
			prior := decidetest.ReviewRow(config.RoleArchitecture, ledger.OutcomeMore, head, decidetest.WithStarted(decidetest.PlanStarted.Add(time.Minute)), decidetest.WithDetail("Search for display name resolvers."))
			f.record(initial, prior)
			ctx := context.Background()
			if err := f.delivery.Apply(ctx, 7, nil, scouted{pr: 70, report: issue.ScoutReport{Head: head, Started: initial.Started, Searched: []string{"repo name"}, Candidates: []issue.Candidate{first}}, rec: initial}); err != nil {
				t.Fatal(err)
			}

			o, err := f.reader.Read(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			act := f.derive(o)
			if act.Kind != decide.ActScout || decidetest.ScoutOf(act.Job).Trigger != issue.ScoutMore {
				t.Fatalf("next action = %+v, want scout triggered by %s", act, issue.ScoutMore)
			}
			if err := f.scout(ctx, act, o); err != nil {
				t.Fatal(err)
			}
			o, err = f.reader.Read(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if act := f.derive(o); act.Kind != decide.ActArchReview {
				t.Fatalf("after rerun: next action = %s, want architecture review", act.Kind)
			}
			if err := f.judge(ctx, o); err != nil {
				t.Fatal(err)
			}

			latest := f.document().Ledger.Last()
			if latest == nil || latest.Outcome != ledger.OutcomeStructured || len(latest.Instances) != len(decisions) {
				t.Fatalf("architectural review = %+v, want %d accepted consolidation decisions", latest, len(decisions))
			}
			brief := h.specs[1].Text
			if !strings.Contains(brief, "Excerpt of a.go:3") {
				t.Error("reviewer's brief is missing the first scout's site")
			}
			if tt.found && !strings.Contains(brief, "Excerpt of c.go:3") {
				t.Error("reviewer's brief is missing the second scout's site")
			}
		})
	}
}

// A repeated scout candidate needs no new judgment. An empty judgment lets
// the later head proceed to correctness review with or without records.
func TestArchitecturalReviewOnLaterHead(t *testing.T) {
	const marker = "Deliberate duplication:"
	const added = "func projectName() string { return \"repo\" }\n"
	const existing = "func repoName() string { return \"repo\" }\n"
	const addedRecord = "// " + marker + " See a.go. Revisit when a third resolver appears.\n"
	const existingRecord = "// " + marker + " See b.go. Revisit when a third resolver appears.\n"
	const pkg = "package example\n"

	for _, tt := range []struct {
		name    string
		records bool
		want    decide.ActionKind
	}{
		{"records present", true, decide.ActReview},
		{"records missing", false, decide.ActReview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := decidetest.DuplicateInstance()
			in.Decision, in.Revisit = ledger.DecisionLeave, "A third resolver appears."
			in.Relation, in.Reason = "similar", "The project label and repository name vary independently."
			h := &script{results: []string{
				jobstest.JSON(archResult{Status: "judged", Summary: "The earlier decision still stands.", Instances: []ledger.Instance{in}}),
				jobstest.JSON(archResult{Status: "judged", Summary: "No new instance needs a decision.", Instances: []ledger.Instance{}}),
			}}
			f := newHeadFixture(t, h)
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1, RerunLines: 6, Marker: marker}
				c.Models = map[string]config.Model{"two/c": {ID: "review", Family: "review"}}
			})
			const branch = "kindling/issue-7"
			f.repo.Commit("main", map[string]string{"a.go": pkg + "\n" + existing}, "existing resolver")
			earlier := f.repo.Commit(branch, map[string]string{"b.go": pkg + "\n" + added}, "add duplicate resolver")
			files := map[string]string{"c.go": pkg + "\nconst maxResults = 10\n"}
			if tt.records {
				files["a.go"] = pkg + existingRecord + existing
				files["b.go"] = pkg + addedRecord + added
			}
			head := f.repo.Commit(branch, files, "revise the change after architectural review")
			f.edit(func(st *githubtest.State) {
				st.PR = githubtest.OpenPR(head, true)
				st.PR.Head.Ref = branch
			})

			prior := ledger.Attempt{Role: config.RoleArchitecture, Head: earlier, Started: decidetest.PlanStarted, PR: 70, Outcome: ledger.OutcomeRestructure, Instances: []ledger.Instance{in}}
			scout := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(head), decidetest.WithStarted(decidetest.PlanStarted.Add(time.Minute)))
			scout.Trigger = issue.ScoutAdded
			scout.Candidates = 1
			f.record(prior, scout)
			ctx := context.Background()
			report := issue.ScoutReport{Head: head, Started: scout.Started, Searched: []string{"repo name"}, Candidates: []issue.Candidate{duplicateCandidate()}}
			if err := f.delivery.Apply(ctx, 7, nil, scouted{pr: 70, report: report, rec: scout}); err != nil {
				t.Fatal(err)
			}
			o, err := f.reader.Read(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if o.PRLines < 6 || o.AddedSince != 0 {
				t.Fatalf("PR size = %d, added since scout = %d, want at least 6 and 0", o.PRLines, o.AddedSince)
			}
			if act := f.derive(o); act.Kind != decide.ActArchReview {
				t.Fatalf("next action = %s, want architecture review", act.Kind)
			}
			if err := f.judge(ctx, o); err != nil {
				t.Fatal(err)
			}

			if len(h.specs) != 2 {
				t.Fatalf("reviewer ran %d times, want an initial turn and a repair", len(h.specs))
			}
			spec := h.specs[0]
			if !strings.Contains(spec.Text, "/launch/changes.patch") {
				t.Error("reviewer's brief is missing /launch/changes.patch")
			}
			if diff, ok := spec.Files["changes.patch"]; !ok {
				t.Error("the turn places no changes.patch")
			} else if strings.Contains(diff, added) || strings.Contains(diff, "\n+"+addedRecord) != tt.records {
				t.Errorf("changes.patch should show changes since the earlier judgment, got:\n%s", diff)
			}
			if brief := h.specs[1].Text; !strings.Contains(brief, "omit") {
				t.Errorf("repair does not say to omit the settled entry: %s", brief)
			}
			latest := f.document().Ledger.Last()
			if latest == nil || latest.Outcome != ledger.OutcomeStructured || len(latest.Instances) != 0 {
				t.Fatalf("architectural review = %+v, want an accepted empty judgment", latest)
			}
			act := f.next()
			if act.Kind != tt.want {
				t.Fatalf("next action = %s, want %s", act.Kind, tt.want)
			}
		})
	}
}

func spreadFixture(t *testing.T, h *script, tests bool, minAdded int) (*headFixture, string, map[string]string) {
	t.Helper()
	f := newHeadFixture(t, h)
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{
			Code:     []string{"**/*.go"},
			Tests:    []string{"**/*_test.go"},
			MinAdded: minAdded,
			Marker:   "Deliberate duplication:",
		}
		c.Roles = map[string]config.RoleSpec{
			config.RoleScout:        {Profiles: []string{"two/c/low"}},
			config.RoleArchitecture: {Profiles: []string{"two/c/low"}},
		}
		c.Models = map[string]config.Model{"two/c": {ID: "review", Family: "independent"}}
	})
	old, changed := map[string]string{}, map[string]string{}
	for _, name := range []string{"a", "b", "c", "d"} {
		if tests {
			name += "_test"
		}
		old[name+".go"] = "package fixture\n\nvar " + name + " = resolveOld()\n"
		changed[name+".go"] = strings.ReplaceAll(old[name+".go"], "resolveOld", "resolveNew")
	}
	old["existing.go"] = "package fixture\n\nvar existing = resolveNew()\n"
	f.repo.Commit("main", old, "old callers")
	const branch = "kindling/issue-7"
	head := f.repo.Commit(branch, changed, "rename callers")
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.Head.Ref = branch
		st.PR.Base.Ref = "main"
	})
	f.record(decidetest.Implemented(head, 0))
	return f, head, old
}

// Reject gating spread on scout output or code-only paths, and using separate
// reviewer calls for the two kinds of evidence.
func TestSpreadJudgmentWithScout(t *testing.T) {
	for _, name := range []string{"empty scout", "test only", "mixed"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := &script{}
			minAdded := 1
			if name == "test only" {
				minAdded = 100
			}
			f, head, _ := spreadFixture(t, h, name == "test only", minAdded)
			o := f.read()
			if len(o.SpreadHead.Candidates) != 1 {
				t.Fatalf("repeated edits = %+v", o.SpreadHead)
			}
			c := o.SpreadHead.Candidates[0]
			var instances []ledger.Instance
			if name != "test only" {
				report := scoutResult{Searched: []string{"resolver"}}
				if name == "mixed" {
					candidate := duplicateCandidate()
					candidate.Sites[0].At.Path = "existing.go"
					report.Candidates = []issue.Candidate{candidate}
					instance := decidetest.DuplicateInstance()
					instance.Existing[0].Path = "existing.go"
					instances = []ledger.Instance{repairInstance(instance, "var existing =")}
				}
				h.results = append(h.results, jobstest.JSON(report))
				act := f.derive(o)
				if act.Kind != decide.ActScout {
					t.Fatalf("first action = %+v", act)
				}
				if err := f.scout(ctx, act, o); err != nil {
					t.Fatal(err)
				}
				o = f.read()
			}
			answer := jobstest.SpreadAnswer(c, "leave")
			answer.Reason = "This is a one-time rename."
			h.results = append(h.results, jobstest.JSON(archResult{Status: "judged", Instances: instances, SpreadAnswers: []roles.SpreadAnswer{answer}}))
			if act := f.derive(o); act.Kind != decide.ActArchReview {
				t.Fatalf("action = %+v, want architectural judgment", act)
			}
			if err := f.judge(ctx, o); err != nil {
				t.Fatal(err)
			}
			last := f.lastAttempt(config.RoleArchitecture)
			if !last.ArchJudgment() || len(last.SpreadAnswers) != 1 || len(last.Instances) != len(instances) {
				t.Fatalf("judgment = %+v", last)
			}
			if !strings.Contains(h.specs[len(h.specs)-1].Text, c.ID) || len(h.specs) != len(h.results) {
				t.Fatalf("expected one joint judgment with evidence, got %d runs", len(h.specs))
			}
			if act := f.next(); act.Kind != decide.ActReview {
				t.Fatalf("unchanged head action = %+v", act)
			}
			f.repo.Commit("main", map[string]string{"unrelated.txt": "new base\n"}, "advance base")
			f.repo.Run(f.repo.Origin, "checkout", "-q", "kindling/issue-7")
			f.repo.Run(f.repo.Origin, "rebase", "main")
			rebased := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
			f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
			f.edit(func(st *githubtest.State) { st.PR.Head.SHA = rebased })
			f.record(append(f.ledger(), decidetest.RebasedRow(head, rebased))...)
			o = f.read()
			if len(o.SpreadHead.Candidates) != 0 || f.derive(o).Kind != decide.ActReview {
				t.Fatalf("unchanged rebase repeats review: %+v", o.SpreadHead)
			}
			if len(f.commentsOn(70, "Repeated-edit answers")) != 1 {
				t.Fatal("spread decision not published once")
			}
		})
	}
}

// A refused combined judgment must get one repair, then let correctness
// proceed, even if all supplied candidate decisions were omitted.
func TestSpreadRefusedJudgment(t *testing.T) {
	h := &script{}
	f, _, _ := spreadFixture(t, h, true, 100)
	o := f.read()
	c := o.SpreadHead.Candidates[0]
	a := jobstest.SpreadAnswer(c, "consolidate")
	a.Candidates[0].Evidence = []string{"unknown"}
	h.results = []string{
		jobstest.JSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{a}}),
		jobstest.JSON(archResult{Status: "judged"}),
	}
	if err := f.judge(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || h.specs[1].Session != "s1" ||
		!strings.Contains(h.specs[1].Text, "unknown") || !strings.Contains(h.specs[1].Text, "leave or issue") {
		t.Fatalf("repair did not explain invalid citations and decision: %+v", h.specs)
	}
	if last := f.lastAttempt(config.RoleArchitecture); !last.Refused {
		t.Fatalf("accepted missing spread answer: %+v", last)
	}
	if act := f.next(); act.Kind != decide.ActReview {
		t.Fatalf("refused judgment blocked correctness: %+v", act)
	}
}

// A failed mixed judgment spends the spread candidate's turn, but must leave
// the scout report available for the duplicate review's existing retries.
func TestSpreadFailurePreservesScoutRetries(t *testing.T) {
	for _, name := range []string{"refused then judged", "refusal limit", ledger.OutcomeTimeout, ledger.OutcomeAbandoned, "timeout then refused"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := &script{}
			f, head, _ := spreadFixture(t, h, false, 1)
			o := f.read()
			candidate := duplicateCandidate()
			candidate.Sites[0].At.Path = "existing.go"
			h.results = []string{jobstest.JSON(scoutResult{Searched: []string{"resolver"}, Candidates: []issue.Candidate{candidate}})}
			act := f.derive(o)
			if act.Kind != decide.ActScout {
				t.Fatalf("first action = %+v", act)
			}
			if err := f.scout(ctx, act, o); err != nil {
				t.Fatal(err)
			}
			o = f.read()
			if len(o.SpreadHead.Candidates) != 1 || o.ScoutReport == nil || len(o.ScoutReport.Candidates) != 1 {
				t.Fatalf("expected both kinds of candidate, got %+v and %+v", o.SpreadHead, o.ScoutReport)
			}
			instance := decidetest.DuplicateInstance()
			instance.Existing[0].Path = "existing.go"
			instance = repairInstance(instance, "var existing =")
			judgment := jobstest.JSON(archResult{Status: "judged", Instances: []ledger.Instance{instance}})
			if name == ledger.OutcomeTimeout || name == ledger.OutcomeAbandoned || name == "timeout then refused" {
				// Recover the failed combined attempt from the ledger, as
				// observation does after a timeout or interrupted launch.
				outcome := ledger.OutcomeTimeout
				if name == ledger.OutcomeAbandoned {
					outcome = ledger.OutcomeAbandoned
				}
				f.record(append(f.ledger(), ledger.Attempt{
					Role:             config.RoleArchitecture,
					Head:             head,
					PR:               70,
					PlanStarted:      o.PlanScope(),
					Outcome:          outcome,
					Candidates:       1,
					SpreadCandidates: o.SpreadHead.Candidates,
				})...)
			} else {
				// A valid duplicate decision without the spread answer
				// cannot pass either the initial judgment or its repair.
				h.results = append(h.results, judgment, judgment)
				if err := f.judge(ctx, o); err != nil {
					t.Fatal(err)
				}
				if last := f.lastAttempt(config.RoleArchitecture); !last.Refused || last.Candidates != 1 {
					t.Fatalf("combined judgment was not refused: %+v", last)
				}
				// No pass has run since, so only the job's own update can
				// have shown it.
				if comments := f.commentsOn(70, "retain their normal review policy"); len(comments) != 1 {
					t.Fatalf("refused combined judgment comments = %q", comments)
				}
			}
			o = f.read()
			if act := f.derive(o); act.Kind != decide.ActArchReview {
				t.Fatalf("failed combined judgment lost duplicate retry: %+v", act)
			}
			if len(o.SpreadHead.Candidates) != 0 || o.ScoutReport == nil || len(o.ScoutReport.Candidates) != 1 {
				t.Fatalf("retry evidence = %+v and %+v", o.SpreadHead, o.ScoutReport)
			}
			refuseRetry := name == "refusal limit" || name == "timeout then refused"
			if refuseRetry {
				instance.Added.Line = 99
				bad := jobstest.JSON(archResult{Status: "judged", Instances: []ledger.Instance{instance}})
				h.results = append(h.results, bad, bad)
			} else {
				h.results = append(h.results, judgment)
			}
			if err := f.judge(ctx, o); err != nil {
				t.Fatal(err)
			}
			last := f.lastAttempt(config.RoleArchitecture)
			if len(last.SpreadCandidates) != 0 {
				t.Fatalf("duplicate retry judged spread again: %+v", last)
			}
			if refuseRetry {
				if !last.Refused {
					t.Fatalf("invalid duplicate retry accepted: %+v", last)
				}
			} else if !last.ArchJudgment() || len(last.Instances) != 1 {
				t.Fatalf("duplicate retry did not record its judgment: %+v", last)
			}
			want := decide.ActReview
			if name == "timeout then refused" {
				want = decide.ActEscalate
			}
			if act := f.next(); act.Kind != want {
				t.Fatalf("duplicate review did not settle at its usual limit: %+v", act)
			}
		})
	}
}

// Exhausting a wider scout search must neither revive its earlier candidates
// during spread review nor cause a new scout after spread has been judged.
func TestScoutExhaustionAllowsIndependentSpreadJudgment(t *testing.T) {
	ctx := context.Background()
	h := &script{}
	f, head, _ := spreadFixture(t, h, false, 1)
	candidate := duplicateCandidate()
	candidate.Sites[0].At.Path = "existing.go"
	bad := duplicateCandidate()
	bad.Added.Line = 99
	badReport := jobstest.JSON(scoutResult{Searched: []string{"resolver"}, Candidates: []issue.Candidate{bad}})
	h.results = []string{
		jobstest.JSON(scoutResult{Searched: []string{"resolver"}, Candidates: []issue.Candidate{candidate}}),
		badReport,
		badReport,
		badReport,
		badReport,
	}
	o := f.read()
	scoutNext := func(o observe.Observation) {
		t.Helper()
		act := f.derive(o)
		if act.Kind != decide.ActScout {
			t.Fatalf("next action = %s, want scout", act.Kind)
		}
		if err := f.scout(ctx, act, o); err != nil {
			t.Fatal(err)
		}
	}
	scoutNext(o)
	o = f.read()
	more := ledger.Attempt{
		Role:             config.RoleArchitecture,
		Outcome:          ledger.OutcomeMore,
		Detail:           "Find recovery callers.",
		Head:             head,
		PR:               o.PR.Number,
		Started:          o.Scout.Started.Add(time.Second),
		Candidates:       1,
		SpreadCandidates: o.SpreadHead.Candidates,
	}
	f.record(append(f.ledger(), more)...)
	for range ledger.MaxHarnessFailures {
		scoutNext(f.read())
	}

	o = f.read()
	if act := f.derive(o); act.Kind != decide.ActArchReview {
		t.Fatalf("after scout refusals: %s, want independent spread review", act.Kind)
	}
	if len(o.SpreadHead.Candidates) != 1 {
		t.Fatalf("spread candidates = %+v, want one", o.SpreadHead.Candidates)
	}
	h.results = append(h.results, jobstest.JSON(archResult{
		Status:        "judged",
		Instances:     []ledger.Instance{},
		SpreadAnswers: []roles.SpreadAnswer{jobstest.SpreadAnswer(o.SpreadHead.Candidates[0], "leave")},
	}))
	if err := f.judge(ctx, o); err != nil {
		t.Fatal(err)
	}
	last := f.lastAttempt(config.RoleArchitecture)
	if !last.ArchJudgment() || last.Candidates != 0 || len(last.SpreadAnswers) != 1 {
		t.Fatalf("spread judgment revived the unjudged scout candidate: %+v", last)
	}
	if act := f.next(); act.Kind != decide.ActReview {
		t.Fatalf("after spread judgment: %s, want correctness review", act.Kind)
	}
	if last := f.document().Ledger.IncompleteArchitecture(head, o.PlanScope()); last == nil || last.Role != config.RoleScout {
		t.Fatalf("incomplete scout outcome = %+v, want the scout refusal", last)
	}
}

// Reject filing judgments eagerly, filing a removed edit, losing the standing
// issue on an intake match, or filing a second issue after a repeated merge.
func TestSpreadFilesAtMerge(t *testing.T) {
	for _, name := range []string{"survives", "removed", "covered", "intake", "duplicate", "cap"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := &script{}
			f, head, old := spreadFixture(t, h, false, 100)
			if name == "covered" {
				f.add(github.Issue{Number: 91, Title: "Repeated edit Old New", Body: "a.go b.go c.go d.go\n\n**Done when:** Resolve the repository name."})
			}
			o := f.read()
			c := o.SpreadHead.Candidates[0]
			a := jobstest.SpreadAnswer(c, "issue")
			a.Correction = &roles.SpreadCorrection{
				Title:      "Resolve the repository name",
				Kind:       "task",
				Change:     "One implementation serves the sites at b.go:3 and existing.go:3.",
				Acceptance: "One implementation serves the sites at b.go:3 and existing.go:3.",
				Planning:   "plan",
			}
			var instances []ledger.Instance
			if name == "covered" {
				_, matches, err := f.arch.SpreadBrief(ctx, o.Snapshot)
				if err != nil || !matches[0].Matches[91] {
					t.Fatalf("missing offered match: %v, %v", matches, err)
				}
				number := 91
				a.CoveredBy, a.Correction = &number, nil
			}
			if name == "intake" {
				d, err := consolidation.SpreadDraft(a, o.SpreadHead.Candidates, 70)
				if err != nil {
					t.Fatal(err)
				}
				f.add(github.Issue{Number: 91, Title: d.Title, Body: d.Body})
			}
			if name == "duplicate" {
				in := decidetest.DuplicateInstance()
				in.Existing[0].Path = "existing.go"
				instances = []ledger.Instance{repairInstance(in, "var existing =")}
				// A scout supplies the existing site for the joint judgment.
				candidate := duplicateCandidate()
				candidate.Sites[0].At.Path = "existing.go"
				o.ScoutReport = &issue.ScoutReport{Candidates: []issue.Candidate{candidate}}
			}
			h.results = []string{jobstest.JSON(archResult{Status: "judged", Instances: instances, SpreadAnswers: []roles.SpreadAnswer{a}})}
			if err := f.judge(ctx, o); err != nil {
				t.Fatal(err)
			}
			if last := f.lastAttempt(config.RoleArchitecture); !last.ArchJudgment() {
				t.Fatalf("invalid judgment: %+v", last)
			}
			if len(f.created()) != 0 {
				t.Fatal("filed correction before merge")
			}
			if name == "removed" {
				delete(old, "existing.go")
				head = f.repo.Commit("kindling/issue-7", old, "remove repeated edit")
			}
			// Squash onto main so merge selection can read the actual merged change.
			f.repo.Run(f.repo.Origin, "merge", "--squash", "kindling/issue-7")
			if name == "removed" {
				// A squash without a remaining diff cannot commit; keep an unrelated change.
				f.repo.Commit("main", map[string]string{"unrelated.txt": "remaining change\n"}, "squash")
			} else {
				f.repo.Run(f.repo.Origin, "commit", "-m", "squash")
			}
			merged := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
			f.edit(func(st *githubtest.State) {
				st.PR.Head.SHA = head
				st.PR.State, st.PR.Merged, st.PR.MergeCommitSHA = "closed", true, merged
			})
			if name == "cap" {
				f.configure(func(c *config.Config) { c.Limits.FiledDrafts = 0 })
			}
			f.must()
			f.must()
			want := 1
			if name == "removed" || name == "covered" || name == "intake" || name == "cap" {
				want = 0
			}
			if len(f.created()) != want {
				t.Fatalf("filed %d corrections, want %d: %+v", len(f.created()), want, f.created())
			}
			doc := f.document()
			key := issue.SpreadKey(a, 70)
			standing := doc.Filed[70][key]
			if paths := doc.SpreadPaths[70][key]; standing > 0 && len(paths) != 4 || standing == 0 && len(paths) != 0 {
				t.Fatalf("stored comparison paths = %v for standing issue %d", paths, standing)
			}
			if (name == "removed" || name == "cap") && standing != 0 || (name == "covered" || name == "intake") && standing != 91 ||
				want == 1 && standing != f.created()[0].Number {
				t.Fatalf("standing issue = %d", standing)
			}
			if name == "cap" && (f.state().Issue.State != "closed" || len(f.commentsOn(7, "filing limit")) != 1) {
				t.Fatal("filing cap was not reported without blocking closure")
			}
		})
	}
}

// A change below the floor, or an edit already present in a stack parent,
// must not trigger an architecture call on the child.
func TestSpreadHeadFloorAndOwnBase(t *testing.T) {
	h := &script{}
	f, head, _ := spreadFixture(t, h, false, 100)
	f.configure(func(c *config.Config) { c.Spread.RepeatFiles = 5 })
	if o := f.read(); len(o.SpreadHead.Candidates) != 0 || f.derive(o).Kind != decide.ActReview {
		t.Fatalf("below-floor change reached architectural review: %+v", o.SpreadHead)
	}
	f.configure(func(c *config.Config) { c.Spread.RepeatFiles = 4 })
	f.repo.Run(f.repo.Origin, "branch", "stack-parent", head)
	child := f.repo.Commit("kindling/issue-7", map[string]string{"unrelated.txt": "child change\n"}, "child")
	f.edit(func(st *githubtest.State) {
		st.PR.Head.SHA = child
		st.PR.Base.Ref = "stack-parent"
	})
	f.record(decidetest.Implemented(child, 0))
	if o := f.read(); len(o.SpreadHead.Candidates) != 0 || f.derive(o).Kind != decide.ActReview {
		t.Fatalf("stack parent's edits reached child's architectural review: %+v", o.SpreadHead)
	}
}

func decisionDelivery(head string, files map[string]string, sites ...roles.DecisionSite) ledger.Attempt {
	a := decidetest.Implemented(head, 0)
	a.Decisions = []roles.DecisionGroup{{Decision: "Extend role registration and dispatch", Sites: sites}}
	account := spread.CaptureAuthorAccount(a.Decisions, func(site roles.DecisionSite) string {
		return strings.Split(files[site.Path], "\n")[site.Line-1]
	})
	a.DecisionAccount = &account
	return a
}

func recordSpreadHead(f *headFixture, a ledger.Attempt) {
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = a.Head })
	f.record(append(f.ledger(), a)...)
}

func threeDecisionFiles() []roles.DecisionSite {
	return []roles.DecisionSite{{Path: "a.go", Line: 4}, {Path: "b.go", Line: 4}, {Path: "c.go", Line: 4}}
}

func authorSpreadFixture(t *testing.T, minAdded int) (*headFixture, *script, string, map[string]string) {
	t.Helper()
	h := &script{}
	f, before, files := spreadFixture(t, h, false, minAdded)
	delete(files, "existing.go")
	files["a.go"] += "var roles = []string{\"newRole\"}\n"
	files["b.go"] += "const dispatchNewRole = 1\n"
	files["c.go"] += "func registerNewRole() {}\n"
	head := f.repo.Commit(decisionBranch, files, "extend unlike role lists")
	// The fixture's first delivery was setup for a repeated edit. The work
	// under test starts with the checked author delivery.
	f.record()
	if head == before {
		t.Fatal("fixture did not change the PR")
	}
	recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
	return f, h, head, files
}

func runSpreadJudgment(t *testing.T, f *headFixture, h *script, o observe.Observation, answers []roles.SpreadAnswer) {
	t.Helper()
	if act := f.derive(o); act.Kind != decide.ActArchReview {
		t.Fatalf("action = %+v, want architecture judgment", act)
	}
	h.results = append(h.results, jobstest.JSON(archResult{Status: "judged", SpreadAnswers: answers}))
	if err := f.judge(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if last := f.lastAttempt(config.RoleArchitecture); !last.ArchJudgment() || len(last.SpreadAnswers) != len(answers) {
		t.Fatalf("judgment = %+v", last)
	}
	if len(h.specs) != len(h.results) {
		t.Fatalf("launched %d turns for %d results", len(h.specs), len(h.results))
	}
}

// Unlike role additions must trigger a single judgment even with an empty
// scout. Its supported correction files at merge.
func TestAuthorDecisionSpreadWithEmptyScout(t *testing.T) {
	f, h, head, files := authorSpreadFixture(t, 1)
	group := append(threeDecisionFiles(), roles.DecisionSite{Path: "d.go", Line: 3})
	f.record(decisionDelivery(head, files, group...))
	o := f.read()
	if act := f.derive(o); act.Kind != decide.ActScout {
		t.Fatalf("action = %+v, want scout", act)
	} else {
		h.results = append(h.results, jobstest.JSON(scoutResult{Searched: []string{"role"}}))
		if err := f.scout(t.Context(), act, o); err != nil {
			t.Fatal(err)
		}
	}
	o = f.read()
	if len(o.SpreadHead.Candidates) != 1 || o.SpreadHead.Candidates[0].Kind != spread.AuthorDecision {
		t.Fatalf("spread = %+v", o.SpreadHead)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{jobstest.SpreadIssue(o.SpreadHead.Candidates[0])})
	if len(h.specs) != 2 || f.next().Kind != decide.ActReview {
		t.Fatal("expected one scout and one judgment before correctness")
	}
	last := f.lastAttempt(config.RoleArchitecture)
	if len(last.SpreadDiscarded) != 1 || last.SpreadDiscarded[0].Path != "d.go" ||
		!strings.Contains(h.specs[1].Text, "Discarded author site") ||
		len(f.commentsOn(70, "Discarded author site")) != 1 {
		t.Fatalf("discarded site was not reported: %+v", last.SpreadDiscarded)
	}
	squashSpreadHead(t, f)
	if len(f.created()) != 1 {
		t.Fatalf("expected one supported correction: %+v", f.created())
	}
}

func squashSpreadHead(t *testing.T, f *headFixture) {
	t.Helper()
	squashSpreadTree(t, f, func() {})
	f.must()
	f.must()
}

func squashSpreadTree(t *testing.T, f *headFixture, editTree func()) string {
	t.Helper()
	f.repo.Run(f.repo.Origin, "merge", "--squash", decisionBranch)
	editTree()
	f.repo.Run(f.repo.Origin, "commit", "-m", "squash")
	merged := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.edit(func(st *githubtest.State) {
		st.PR.State, st.PR.Merged, st.PR.MergeCommitSHA = "closed", true, merged
	})
	return merged
}

// Five repeated edits and an equally wide author group share the same cap,
// with the author group first on a tie.
func TestMixedDecisionSpreadSharesCap(t *testing.T) {
	h := &script{}
	f, _, _ := spreadFixture(t, h, false, 100)
	before, after := map[string]string{}, map[string]string{}
	var sites []roles.DecisionSite
	for i, path := range []string{"aa.go", "bb.go", "cc.go", "dd.go"} {
		for j := range 5 {
			before[path] += fmt.Sprintf("call%d(old%d)\n", i, j)
			after[path] += fmt.Sprintf("call%d(new%d + value)\n", i, j)
		}
		after[path] += fmt.Sprintf("roleList%d()\n", i)
		sites = append(sites, roles.DecisionSite{Path: path, Line: 6})
	}
	f.repo.Commit("main", before, "base calls")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	f.repo.Run(f.repo.Origin, "branch", "-f", decisionBranch, "main")
	head := f.repo.Commit(decisionBranch, after, "extend five calls and role lists")
	recordSpreadHead(f, decisionDelivery(head, after, sites...))
	o := f.read()
	if len(o.SpreadHead.Candidates) != 5 || len(o.SpreadHead.Identities) != 6 ||
		o.SpreadHead.OmittedCandidates != 1 || o.SpreadHead.Candidates[0].Kind != spread.AuthorDecision {
		t.Fatalf("mixed candidates or order = %+v", o.SpreadHead)
	}
	var answers []roles.SpreadAnswer
	for _, c := range o.SpreadHead.Candidates {
		answers = append(answers, jobstest.SpreadAnswer(c, "leave"))
	}
	runSpreadJudgment(t, f, h, o, answers)
	if len(h.specs) != 1 || f.next().Kind != decide.ActReview {
		t.Fatal("mixed evidence did not settle in one judgment")
	}
}

// The author judgment must survive a rebase and an exact rename before a
// delivery without From edits enough lines to obscure the two-endpoint move.
func TestDecisionSpreadCarriesThroughRenameAndDelivery(t *testing.T) {
	f, h, a, files := authorSpreadFixture(t, 100)
	o := f.read()
	c := o.SpreadHead.Candidates[0]
	answer := jobstest.SpreadIssue(c)
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answer})
	f.repo.Commit("main", map[string]string{"unrelated.txt": "advance base\n"}, "new base")
	f.repo.Run(f.repo.Origin, "checkout", "-q", decisionBranch)
	f.repo.Run(f.repo.Origin, "rebase", "main")
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	recordSpreadHead(f, decidetest.RebasedRow(a, rebased))
	if got := f.read().SpreadHead; len(got.Candidates) != 0 {
		t.Fatalf("unchanged rebase demanded another judgment: %+v", got)
	}
	f.repo.Run(f.repo.Origin, "mv", "a.go", "renamed.go")
	f.repo.Run(f.repo.Origin, "commit", "-m", "rename cited file")
	b := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	recordSpreadHead(f, decidetest.RebasedRow(rebased, b))
	if got := f.read().SpreadHead; len(got.Candidates) != 0 || len(got.Discarded) != 0 {
		t.Fatalf("rename lost the decision or its judgment: %+v", got)
	}
	files["renamed.go"] = strings.Replace(files["a.go"], "package fixture\n\nvar a = resolveOld()", "package moved\n\nvar other = fixtureResolver()", 1)
	head := f.repo.Commit(decisionBranch, map[string]string{"renamed.go": files["renamed.go"]}, "edit renamed file")
	sites := threeDecisionFiles()
	sites[0].Path = "renamed.go"
	recordSpreadHead(f, decisionDelivery(head, files, sites...))
	got := f.read().SpreadHead
	if len(got.Candidates) != 0 || len(got.Identities) != 1 || got.Identities[0].ID == c.ID {
		t.Fatalf("delivery after rename did not carry judgment: %+v", got)
	}
	git := f.repo.WS.LiteralMirrorGit(t.Context())
	translation, err := spread.ReadTreeTranslation(git, a, head, f.cfg.Architecture.Classify)
	if err != nil || len(spread.MatchHead(o.SpreadHead, got, translation)) != 0 {
		t.Fatalf("fixture must defeat endpoint matching: %v", err)
	}
	squashSpreadHead(t, f)
	key := issue.SpreadKey(answer, 70)
	doc, created := f.document(), f.created()
	if len(created) != 1 || doc.Filed[70][key] != created[0].Number || !strings.Contains(created[0].Body, `"renamed.go":4`) {
		t.Fatalf("renamed correction under original key %s: filed %v, created %+v", key, doc.Filed, created)
	}
	merged := doc.SpreadMerges[70]
	cohort := merged.Cohorts[key]
	if len(cohort) != 1 || cohort[0].ID != c.ID || len(cohort[0].Key.Names(merged.Revision)) != 3 {
		t.Fatalf("cohort under original key = %+v", cohort)
	}
}

// Reject checking the PR head in place of the squash, requiring an unchanged
// identity, or storing a correction's surviving sites as its whole cohort.
func TestDecisionSpreadRechecksSquash(t *testing.T) {
	for _, filesBefore := range []int{3, 4} {
		t.Run(fmt.Sprint(filesBefore), func(t *testing.T) {
			f, h, _, files := authorSpreadFixture(t, 100)
			if filesBefore == 4 {
				files["d.go"] += "func listNewRole() {}\n"
				head := f.repo.Commit(decisionBranch, files, "add a fourth decision site")
				sites := append(threeDecisionFiles(), roles.DecisionSite{Path: "d.go", Line: 4})
				recordSpreadHead(f, decisionDelivery(head, files, sites...))
			}
			o := f.read()
			c := o.SpreadHead.Candidates[0]
			answer := jobstest.SpreadIssue(c)
			runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answer})
			merge := squashSpreadTree(t, f, func() {
				if filesBefore == 4 {
					f.repo.Run(f.repo.Origin, "rm", "-f", "a.go")
				} else {
					f.repo.Run(f.repo.Origin, "restore", "--source=HEAD", "--staged", "--worktree", "a.go")
				}
			})
			// The merge's parent must work even when the original base ref is gone.
			f.edit(func(st *githubtest.State) { st.PR.Base.Ref = "removed-base" })
			if filesBefore == 4 {
				// Lose the first closure attempt after recording the filing, so
				// the reopened store must resume while the source is still open.
				f.edit(func(st *githubtest.State) { st.FailOn = "close issues/7" })
				if err := f.finish(); err == nil || f.state().Issue.State != "open" {
					t.Fatalf("closing failure did not leave the issue open: %v", err)
				}
			} else {
				f.must()
			}
			doc, created := f.document(), f.created()
			record := doc.SpreadMerges[70]
			if record.Revision != merge || len(record.Decisions) != 1 || len(record.Decisions[0].Sites) != filesBefore-1 ||
				record.Decisions[0].Sites[0].Path != "b.go" {
				t.Fatalf("squash record = %+v, want %d surviving sites", record, filesBefore-1)
			}
			key := issue.SpreadKey(answer, 70)
			cohort := record.Cohorts[key]
			if filesBefore == 3 {
				if len(created) != 0 || len(record.Cohorts) != 0 || doc.Filed[70][key] != 0 {
					t.Fatalf("below-floor correction filed: %v, created %+v", doc.Filed, created)
				}
				return
			}
			if len(created) != 1 || doc.Filed[70][key] != created[0].Number || len(cohort) != 1 {
				t.Fatalf("supported correction at %s: %+v, created %+v", key, doc.Filed, created)
			}
			entry := cohort[0]
			names := entry.Key.Names(merge)
			if entry.ID != c.ID || entry.Kind != spread.AuthorDecision || entry.Decision != c.Decision ||
				len(names) != 4 || names[0].Path != "a.go" || names[0].State != spread.Retired ||
				!reflect.DeepEqual(entry.CheckedSites, record.Decisions[0].Sites) {
				t.Fatalf("cohort = %+v, names = %+v", entry, names)
			}
			body := created[0].Body
			if strings.Contains(body, `"a.go":`) || !strings.Contains(body, `"b.go":4`) ||
				!strings.Contains(body, `"c.go":4`) || strings.Contains(body, `"d.go":`) {
				t.Fatalf("expected surviving citation and one replacement, got %s", body)
			}
			f.reopenStore()
			if got := f.document().SpreadMerges[70]; !reflect.DeepEqual(got, record) {
				t.Fatalf("persisted record = %+v, want %+v", got, record)
			}
			f.must()
			if got := f.document().SpreadMerges[70]; !reflect.DeepEqual(got, record) || len(f.created()) != 1 || f.state().Issue.State != "closed" {
				t.Fatalf("after reopening: record %+v, created %+v", got, f.created())
			}
		})
	}
}

// A missing list SHA needs a detail read. If neither has it, rechecking at
// the source head would claim support before the squash can be inspected.
func TestDecisionSpreadWaitsForSquashSHA(t *testing.T) {
	for _, available := range []bool{true, false} {
		t.Run(fmt.Sprintf("detail available %t", available), func(t *testing.T) {
			f, h, _, _ := authorSpreadFixture(t, 100)
			o := f.read()
			runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{jobstest.SpreadIssue(o.SpreadHead.Candidates[0])})
			merge := squashSpreadTree(t, f, func() {})
			f.edit(func(st *githubtest.State) {
				st.OmitListMergeSHA = true
				if !available {
					st.PR.MergeCommitSHA = ""
				}
			})
			if !available {
				if err := f.finish(); err == nil || !strings.Contains(err.Error(), "has no merge commit SHA") {
					t.Fatalf("reconcile without merge SHA = %v", err)
				}
				if f.state().Issue.State != "open" || len(f.created()) != 0 || len(f.document().SpreadMerges) != 0 {
					t.Fatal("missing merge SHA allowed filing, recording or closure")
				}
				f.edit(func(st *githubtest.State) { st.PR.MergeCommitSHA = merge })
			}
			f.must()
			f.must()
			if got := f.document().SpreadMerges[70].Revision; got != merge || len(f.created()) != 1 || f.state().Issue.State != "closed" {
				t.Fatalf("expected one filing using squash %s, got revision %s and %+v", merge, got, f.created())
			}
		})
	}
}

// Ordinary author drafts have no squash evidence to read, even with spread
// enabled and an unavailable PR detail.
func TestFollowUpFilesWithoutSquashSHA(t *testing.T) {
	f := mergedWithAuthorFollowUp(t)
	f.configure(func(c *config.Config) { c.Architecture.Code = []string{"**/*.go"} })
	f.edit(func(st *githubtest.State) { st.FailOn = "GET pulls/70" })
	f.must()
	if f.state().FailOn == "" || len(f.created()) != 1 || len(f.document().SpreadMerges) != 0 {
		t.Fatalf("ordinary follow-up used the squash read or failed to file: %+v", f.created())
	}
}

// A valid judged correction can grow past its body cap after a rename. It
// must be reported as unfiled without preventing the issue from closing.
func TestDecisionSpreadOversizedSquashEvidence(t *testing.T) {
	f, h, _, _ := authorSpreadFixture(t, 100)
	o := f.read()
	answer := jobstest.SpreadIssue(o.SpreadHead.Candidates[0])
	d, err := consolidation.SpreadDraft(answer, o.SpreadHead.Candidates, 70)
	if err != nil {
		t.Fatal(err)
	}
	answer.NextEdit += strings.Repeat("x", field.ProseCap-len(d.Body)-100)
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answer})
	merge := squashSpreadTree(t, f, func() {
		f.repo.Run(f.repo.Origin, "mv", "a.go", strings.Repeat("a", 200)+".go")
	})
	f.must()
	doc := f.document()
	key := issue.SpreadKey(answer, 70)
	if f.state().Issue.State != "closed" || len(f.created()) != 0 || doc.Filed[70][key] != 0 ||
		len(f.commentsOn(7, key+": rendered correction exceeds")) != 1 || doc.SpreadMerges[70].Revision != merge {
		t.Fatalf("oversized correction blocked closure or was filed: %+v", f.created())
	}
}

// A leave still supplies window context. Coverage binds the complete cohort
// to the existing issue and creates no correction issue.
func TestDecisionSpreadKeepsUnfiledSitesAndBindsCoverage(t *testing.T) {
	for _, decision := range []string{"leave", "issue"} {
		t.Run(decision, func(t *testing.T) {
			f, h, _, _ := authorSpreadFixture(t, 100)
			if decision == "issue" {
				f.add(github.Issue{Number: 91, Title: "Extend role registration and dispatch", Body: "a.go b.go c.go\n\n**Done when:** Roles share one registry."})
			}
			o := f.read()
			c := o.SpreadHead.Candidates[0]
			answer := jobstest.SpreadAnswer(c, decision)
			if decision == "issue" {
				_, matches, err := f.arch.SpreadBrief(t.Context(), o.Snapshot)
				if err != nil || !matches[0].Matches[91] {
					t.Fatalf("missing offered coverage: %v, %v", matches, err)
				}
				answer.CoveredBy = new(91)
			}
			runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answer})
			squashSpreadHead(t, f)
			doc := f.document()
			record := doc.SpreadMerges[70]
			if len(f.created()) != 0 || len(record.Decisions) != 1 || len(record.Decisions[0].Sites) != 3 {
				t.Fatalf("merge context %+v, created %+v", record, f.created())
			}
			key := issue.SpreadKey(answer, 70)
			cohort := record.Cohorts[key]
			if decision == "leave" && (len(cohort) != 0 || doc.Filed[70][key] != 0) {
				t.Fatalf("leave recorded as correction: %+v", cohort)
			}
			if decision == "issue" && (doc.Filed[70][key] != 91 || len(cohort) != 1 ||
				len(cohort[0].CheckedSites) != 3 || len(cohort[0].Key.Names(record.Revision)) != 3) {
				t.Fatalf("coverage missing binding or cohort: %v, %+v", doc.Filed, cohort)
			}
		})
	}
}

// A maintainer push has no delivery row. Rebasing it must still carry the
// earlier judgment, file its surviving correction once and retain the
// repeated edit's squash identity.
func TestRepeatedSpreadCarriesThroughUnrecordedPush(t *testing.T) {
	h := &script{}
	f, _, _ := spreadFixture(t, h, false, 100)
	o := f.read()
	c := o.SpreadHead.Candidates[0]
	a := jobstest.SpreadIssue(c)
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{a})

	pushed := f.repo.Commit(decisionBranch, map[string]string{"maintainer.txt": "clarify usage\n"}, "maintainer push")
	f.repo.Commit("main", map[string]string{"base.txt": "advance base\n"}, "new base")
	f.repo.Run(f.repo.Origin, "checkout", "-q", decisionBranch)
	f.repo.Run(f.repo.Origin, "rebase", "main")
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	recordSpreadHead(f, decidetest.RebasedRow(pushed, rebased))
	got := f.read().SpreadHead
	if len(got.Identities) != 1 || got.Identities[0].ID != c.ID {
		t.Fatalf("the repeated edit must still be measured: %+v", got)
	}
	if len(got.Candidates) != 0 {
		t.Errorf("rebasing an unrecorded push reopened its judgment: %+v", got.Candidates)
	}
	squashSpreadHead(t, f)
	doc, key := f.document(), issue.SpreadKey(a, 70)
	if len(f.created()) != 1 || doc.Filed[70][key] != f.created()[0].Number {
		t.Fatalf("expected one filing from the original judgment: %+v", f.created())
	}
	merged := doc.SpreadMerges[70]
	cohort := merged.Cohorts[key]
	if merged.Revision != f.state().PR.MergeCommitSHA || len(merged.Decisions) != 0 ||
		len(cohort) != 1 || cohort[0].Kind != spread.RepeatedEdit || cohort[0].ID != c.ID ||
		cohort[0].Edit != c.Edit || len(cohort[0].Key.Names(merged.Revision)) != c.FileCount {
		t.Fatalf("expected the squash's repeated-edit identity: %+v", merged)
	}
}

// A lost judgment head must neither trigger a fetch nor reopen the judgment.
func TestRepeatedSpreadCarriesWithoutFetchingMissingJudgedHead(t *testing.T) {
	ctx := t.Context()
	h := &script{}
	f, judged, _ := spreadFixture(t, h, false, 100)
	o := f.read()
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{jobstest.SpreadAnswer(o.SpreadHead.Candidates[0], "leave")})

	f.repo.Commit("main", map[string]string{"base.txt": "advance base\n"}, "new base")
	f.repo.Run(f.repo.Origin, "checkout", "-q", decisionBranch)
	f.repo.Run(f.repo.Origin, "rebase", "main")
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")

	missing := strings.Repeat("f", len(judged))
	attempts := f.ledger()
	for i := range attempts {
		if attempts[i].Head == judged {
			attempts[i].Head = missing
		}
		if attempts[i].From == judged {
			attempts[i].From = missing
		}
	}
	f.record(append(attempts, decidetest.RebasedRow(missing, rebased))...)
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = rebased })
	if err := f.repo.WS.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if f.repo.WS.HasCommit(ctx, missing) || !f.repo.WS.HasCommit(ctx, rebased) {
		t.Fatal("fixture mirror must hold only the rebased head of the two recorded heads")
	}
	tokenCalls := 0
	f.repo.Token = func(context.Context) (string, error) {
		tokenCalls++
		return "", fmt.Errorf("unexpected network operation")
	}

	st := f.state()
	o = observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: st.Issue, PR: st.PR, Ledger: f.document().Ledger}}}
	if err := f.reader.ReadArchitecture(ctx, &o, issue.PullRequestRecords{}); err != nil {
		t.Fatal(err)
	}
	if tokenCalls != 0 {
		t.Errorf("token calls = %d, want none", tokenCalls)
	}
	if got := o.SpreadHead; len(got.Identities) != 1 || len(got.Candidates) != 0 {
		t.Errorf("spread = %+v, want one identity and no pending candidates", got)
	}
}

func nitExcludedDecision(t *testing.T) (*headFixture, map[string]string, ledger.Attempt, string) {
	t.Helper()
	f, h, _, files := authorSpreadFixture(t, 100)
	files["d.go"] += "func documentRole() {}\n"
	a := f.repo.Commit(decisionBranch, files, "extend a fourth role list")
	sites := append(threeDecisionFiles(), roles.DecisionSite{Path: "d.go", Line: 4})
	recordSpreadHead(f, decisionDelivery(a, files, sites...))
	o := f.read()
	c := o.SpreadHead.Candidates[0]
	if c.Kind != spread.AuthorDecision || c.FileCount != 4 {
		t.Fatalf("expected a four-file decision before the nit: %+v", c)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{jobstest.SpreadAnswer(c, "leave")})

	fixed := strings.Replace(files["d.go"], "documentRole()", "documentNewRole()", 1)
	nit := decidetest.Implemented(f.repo.Commit(decisionBranch, map[string]string{"d.go": fixed}, "make the role name explicit"), 0)
	nit.From, nit.Nit = a, true
	recordSpreadHead(f, nit)
	got := f.read().SpreadHead
	if len(got.Candidates) != 0 || len(got.Identities) != 1 || got.Identities[0].ID == c.ID || len(got.Discarded) != 1 {
		t.Fatalf("expected a qualifying but excluded decision after the nit: %+v", got)
	}
	return f, files, nit, got.Identities[0].ID
}

// A nit can invalidate one site and leave an otherwise qualifying decision.
// A clean rebase must carry the nit exclusion with the surviving identity.
func TestDecisionSpreadDoesNotReopenNitOnRebase(t *testing.T) {
	f, _, nit, nitID := nitExcludedDecision(t)
	f.repo.Commit("main", map[string]string{"base.txt": "advance base\n"}, "new base")
	f.repo.Run(f.repo.Origin, "checkout", "-q", decisionBranch)
	f.repo.Run(f.repo.Origin, "rebase", "main")
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	recordSpreadHead(f, decidetest.RebasedRow(nit.Head, rebased))
	got := f.read().SpreadHead
	if len(got.Candidates) != 0 || len(got.Identities) != 1 || got.Identities[0].ID != nitID {
		t.Fatalf("rebasing the nit reopened the author decision: %+v", got)
	}
}

func recordNitRestore(f *headFixture, nit ledger.Attempt) {
	f.repo.Run(f.repo.Origin, "branch", "-f", decisionBranch, nit.From)
	recordSpreadHead(f, decidetest.KindlingRow(ledger.OutcomeRestored, decidetest.WithFrom(nit.Head), decidetest.WithHead(nit.From)))
}

// Walking the abandoned nit would retire both judgments before reaching a
// later delivery or maintainer push from the restored head.
func TestDecisionSpreadCarriesAfterNitRestore(t *testing.T) {
	f, h, _, files := authorSpreadFixture(t, 100)
	for _, path := range []string{"a.go", "b.go", "c.go", "d.go"} {
		files[path] = strings.Replace(files[path], "resolveOld", "resolveNew", 1)
	}
	a := f.repo.Commit(decisionBranch, files, "switch all callers and register the role")
	recordSpreadHead(f, decisionDelivery(a, files, threeDecisionFiles()...))
	o := f.read()
	var repeatID, decisionID string
	var answers []roles.SpreadAnswer
	for _, c := range o.SpreadHead.Candidates {
		switch c.Kind {
		case spread.RepeatedEdit:
			repeatID = c.ID
		case spread.AuthorDecision:
			decisionID = c.ID
		}
		answers = append(answers, jobstest.SpreadAnswer(c, "leave"))
	}
	if repeatID == "" || decisionID == "" || len(answers) != 2 {
		t.Fatalf("expected one repeated edit and one author decision: %+v", o.SpreadHead)
	}
	runSpreadJudgment(t, f, h, o, answers)

	fixed := strings.Replace(files["a.go"], "resolveNew", "resolveExplicit", 1)
	fixed = strings.Replace(fixed, "newRole", "explicitRole", 1)
	nit := decidetest.Implemented(f.repo.Commit(decisionBranch, map[string]string{"a.go": fixed}, "make the resolver and role names explicit"), 0)
	nit.From, nit.Nit = a, true
	recordSpreadHead(f, nit)
	if got := f.read().SpreadHead; len(got.Identities) != 0 {
		t.Fatalf("nit still has a qualifying identity: %+v", got)
	}
	recordNitRestore(f, nit)

	pushed := f.repo.Commit(decisionBranch, map[string]string{"maintainer.txt": "clarify usage\n"}, "maintainer push")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = pushed })
	got := f.read().SpreadHead
	if len(got.Identities) != 1 || got.Identities[0].ID != repeatID || len(got.Candidates) != 0 {
		t.Errorf("maintainer push reopened the repeated edit: %+v", got)
	}

	// Take the delivery route from the same restored head and ledger.
	f.repo.Run(f.repo.Origin, "branch", "-f", decisionBranch, a)
	c := f.repo.Commit(decisionBranch, map[string]string{"unrelated.txt": "later delivery\n"}, "update a note")
	recordSpreadHead(f, decisionDelivery(c, files, threeDecisionFiles()...))
	got = f.read().SpreadHead
	if !slices.ContainsFunc(got.Identities, func(i spread.HeadIdentity) bool { return i.ID == decisionID }) || len(got.Candidates) != 0 {
		t.Errorf("delivery reopened the approved decision: %+v", got)
	}
}

// The abandoned nit's three-site exclusion cannot settle a later delivery.
func TestDecisionSpreadDiscardsExclusionAfterNitRestore(t *testing.T) {
	f, files, nit, nitID := nitExcludedDecision(t)
	recordNitRestore(f, nit)
	c := f.repo.Commit(decisionBranch, map[string]string{"unrelated.txt": "later delivery\n"}, "update a note")
	recordSpreadHead(f, decisionDelivery(c, files, threeDecisionFiles()...))
	got := f.read().SpreadHead
	if len(got.Candidates) != 1 || got.Candidates[0].ID != nitID {
		t.Fatalf("expected a fresh judgment on the three-site decision: %+v", got)
	}
}

// A judgment on the recorded delivery rejects walking the abandoned nit.
// One on the unrecorded approved head also rejects simply dropping the nit.
func TestRepeatedSpreadCarriesAfterNitRestoreToUnrecordedHead(t *testing.T) {
	for _, judgeApproved := range []bool{false, true} {
		name := "judged recorded delivery"
		if judgeApproved {
			name = "judged unrecorded approved head"
		}
		t.Run(name, func(t *testing.T) {
			h := &script{}
			f, _, old := spreadFixture(t, h, false, 100)
			o := f.read()
			a := f.repo.Commit(decisionBranch, map[string]string{"maintainer.txt": "clarify usage\n"}, "maintainer push")
			if judgeApproved {
				f.edit(func(st *githubtest.State) { st.PR.Head.SHA = a })
				o = f.read()
			}
			if len(o.SpreadHead.Candidates) != 1 || o.SpreadHead.Candidates[0].Kind != spread.RepeatedEdit {
				t.Fatalf("expected one repeated edit before the nit: %+v", o.SpreadHead)
			}
			candidate := o.SpreadHead.Candidates[0]
			runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{jobstest.SpreadAnswer(candidate, "leave")})

			nit := decidetest.Implemented(f.repo.Commit(decisionBranch, map[string]string{"a.go": old["a.go"]}, "keep the original caller"), 0)
			nit.From, nit.Nit = a, true
			recordSpreadHead(f, nit)
			if got := f.read().SpreadHead; len(got.Identities) != 0 {
				t.Fatalf("nit still has a repeated edit: %+v", got)
			}
			recordNitRestore(f, nit)

			c := f.repo.Commit(decisionBranch, map[string]string{"unrelated.txt": "later delivery\n"}, "update a note")
			recordSpreadHead(f, decidetest.Implemented(c, 0))
			got := f.read().SpreadHead
			if len(got.Identities) != 1 || got.Identities[0].ID != candidate.ID || len(got.Candidates) != 0 {
				t.Fatalf("delivery reopened the repeated edit: %+v", got)
			}
		})
	}
}

// A measured head without the additions retires a judgment. Restoring the
// exact same additions under the same identity needs a fresh judgment.
func TestDecisionSpreadRetiresAcrossAbsentHead(t *testing.T) {
	f, h, _, files := authorSpreadFixture(t, 100)
	o := f.read()
	c := o.SpreadHead.Candidates[0]
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{jobstest.SpreadAnswer(c, "leave")})
	old := map[string]string{"unrelated.txt": "intermediate change\n"}
	for _, site := range threeDecisionFiles() {
		old[site.Path] = strings.Join(strings.SplitN(files[site.Path], "\n", 4)[:3], "\n") + "\n"
	}
	b := f.repo.Commit(decisionBranch, old, "retire role additions")
	recordSpreadHead(f, decidetest.Implemented(b, 0))
	if got := f.read().SpreadHead; len(got.Identities) != 0 {
		t.Fatalf("intermediate head still has the role decision: %+v", got)
	}
	head := f.repo.Commit(decisionBranch, files, "restore role additions")
	recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
	o = f.read()
	if len(o.SpreadHead.Candidates) != 1 || o.SpreadHead.Candidates[0].ID != c.ID {
		t.Fatalf("restored identity did not demand fresh judgment: %+v", o.SpreadHead)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{jobstest.SpreadAnswer(c, "leave")})
}

// Reject clipping during measurement or rendering, sharing spare space only
// with later candidates, and reserving full match excerpts ahead of sites.
// Also reject displayed site labels that diverge from validated citations.
func TestSpreadBriefKeepsWholeCandidatesWithinSharedBudget(t *testing.T) {
	for _, withMatches := range []bool{false, true} {
		t.Run(fmt.Sprintf("matches=%t", withMatches), func(t *testing.T) {
			f, _, old := spreadFixture(t, &script{}, false, 100)
			files := map[string]string{}
			var lines []string
			for _, name := range []string{"a", "b", "c", "d"} {
				path := name + ".go"
				before := fmt.Sprintf("var %s = choose(previousResolver, %q)", name, strings.Repeat("x", 6000))
				after := strings.Replace(before, "previousResolver", "nextResolver", 1)
				old[path] = "package fixture\n\n" + before + "\n"
				files[path] = "package fixture\n\n" + after + "\n"
				lines = append(lines, before, after)
			}
			for path, line := range map[string]string{
				"a.go": `var roles = []string{"newRole"}`,
				"b.go": "const dispatchNewRole = 1",
				"c.go": "func registerNewRole() {}",
			} {
				files[path] += line + "\n"
				lines = append(lines, line)
			}
			f.repo.Commit("main", old, "lengthen existing callers")
			f.repo.Run(f.repo.Origin, "branch", "-f", decisionBranch, "main")
			head := f.repo.Commit(decisionBranch, files, "change callers and extend roles")
			f.record()
			recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
			const matchesPerCandidate = 5
			matchText := []struct{ title, body string }{
				{"Repeated edit previous next", strings.Repeat("Review the repeated edit in a.go b.go c.go d.go.\n", 50)},
				{"Extend role registration and dispatch", strings.Repeat("Extend role registration and dispatch.\n", 60)},
			}
			if withMatches {
				for i, match := range matchText {
					for j := range matchesPerCandidate {
						f.add(github.Issue{Number: 90 + i*matchesPerCandidate + j, Title: match.title, Body: match.body})
					}
				}
			}
			o := f.read()
			candidates := o.SpreadHead.Candidates
			if len(candidates) != 2 || candidates[0].Kind != spread.RepeatedEdit || candidates[1].Kind != spread.AuthorDecision {
				t.Fatalf("expected a wide repeated edit followed by an author decision, got %d candidates", len(candidates))
			}
			brief, evidence, err := f.arch.SpreadBrief(t.Context(), o.Snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if len(brief) > spread.MaxEvidenceBytes || strings.Contains(brief, "bytes omitted") {
				t.Fatalf("brief is %d bytes or has clipped candidate text", len(brief))
			}
			for i, line := range lines {
				quoted, err := json.Marshal(line)
				if err != nil || !strings.Contains(brief, string(quoted)) {
					t.Fatalf("brief is missing full quoted line %d, error %v", i+1, err)
				}
			}
			blocks := strings.Split(brief, "\nSpread candidate ")[1:]
			if len(evidence) != len(candidates) || len(blocks) != len(candidates) {
				t.Fatalf("got %d citation values and %d brief blocks for %d candidates", len(evidence), len(blocks), len(candidates))
			}
			for i, c := range candidates {
				want, labels := c.Citations()
				got := evidence[i]
				if got.ID != want.ID || !maps.Equal(got.Sites, want.Sites) {
					t.Fatalf("candidate %d citations: got %q %v, want %q %v", c.Number, got.ID, got.Sites, want.ID, want.Sites)
				}
				block := blocks[i]
				for _, label := range labels {
					line := fmt.Sprintf("\nEvidence %s at %s (", label, issue.QuoteSpread(want.Sites[label]))
					_, rest, found := strings.Cut(block, line)
					if !found {
						t.Fatalf("candidate %d is missing ordered citation %q", c.Number, strings.TrimSpace(line))
					}
					block = rest
				}
			}
			if !withMatches {
				if len(brief)+len(matchText)*matchesPerCandidate*2000 <= spread.MaxEvidenceBytes {
					t.Fatal("fixture leaves room for full match excerpts")
				}
				return
			}
			for i, e := range evidence {
				for j := range matchesPerCandidate {
					number := 90 + i*matchesPerCandidate + j
					if !e.Matches[number] || !strings.Contains(brief, fmt.Sprintf("Possible coverage #%d:", number)) {
						t.Errorf("candidate %d is missing match #%d, offered %v", i+1, number, e.Matches)
					}
				}
			}
		})
	}
}

// Reject refusing a correction solely because the measured path list does
// not fit beside its cited evidence and acceptance criterion.
func TestWideSpreadCorrectionFilesWithBoundedPathList(t *testing.T) {
	h := &script{}
	f, _, before := spreadFixture(t, h, false, 1000)
	after := map[string]string{}
	for _, path := range []string{"a.go", "b.go", "c.go", "d.go"} {
		after[path] = strings.Replace(before[path], "resolveOld", "resolveNew", 1)
	}
	const wideFiles = 110
	line := fmt.Sprintf("var role = registerLegacy(%q)", strings.Repeat("x", 3000))
	for i := range wideFiles {
		path := fmt.Sprintf("roles/registration_%016d.go", i)
		before[path] = "package fixture\n\n" + line + "\n"
		after[path] = strings.Replace(before[path], "registerLegacy", "registerCurrent", 1)
	}
	f.repo.Commit("main", before, "add legacy role registrations")
	f.repo.Run(f.repo.Origin, "branch", "-f", decisionBranch, "main")
	head := f.repo.Commit(decisionBranch, after, "switch role registrations and resolvers")
	recordSpreadHead(f, decidetest.Implemented(head, 0))
	o := f.read()
	candidates := o.SpreadHead.Candidates
	if len(candidates) != 2 || len(candidates[0].Paths) != wideFiles || len(strings.Join(candidates[0].Paths, ", ")) <= field.ProseCap {
		t.Fatal("expected two candidates and a measured path list larger than the draft body cap")
	}
	wide := candidates[0]
	answer := jobstest.SpreadIssue(wide)
	d, err := consolidation.SpreadDraft(answer, candidates, o.PR.Number)
	if err != nil {
		t.Fatal(err)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answer, jobstest.SpreadAnswer(candidates[1], "leave")})
	squashSpreadHead(t, f)
	created := f.created()
	if len(created) != 1 || !strings.Contains(created[0].Body, d.Body) {
		t.Fatalf("expected the judged correction to file once, got %d issues", len(created))
	}
	body := created[0].Body
	for _, site := range wide.Sites[:2] {
		if !strings.Contains(body, fmt.Sprintf("%s:%d:", issue.QuoteSpread(site.Path), site.NewLine)) {
			t.Errorf("filed correction lost cited site %s", site.Path)
		}
	}
	if !strings.Contains(body, "Affected paths: "+wide.Paths[0]) || !strings.Contains(body, "more paths omitted)") ||
		!strings.Contains(body, issue.DoneWhenHeading+" "+answer.Correction.Acceptance) {
		t.Fatal("filed correction lost the path summary or acceptance criterion")
	}
}

// The actual brief rendering shares the JSON budget. Long leading evidence
// must leave enough short sites for either answer beside another candidate.
func TestDecisionSpreadClipsRenderedEvidence(t *testing.T) {
	h := &script{}
	f, _, _ := spreadFixture(t, h, false, 100)
	for _, name := range []string{"long first site", "JSON quoting"} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{}
			for i, path := range []string{"a.go", "b.go", "c.go", "d.go"} {
				trailing := ""
				if i < 3 {
					gap := ""
					if name == "JSON quoting" {
						gap = strings.Repeat("\u00a0", 12000)
					} else if i == 0 {
						gap = strings.Repeat("x", 70000)
					}
					trailing = fmt.Sprintf("roleList%d(%s)\n", i, gap)
				}
				files[path] = fmt.Sprintf("package fixture\n\nvar %c = resolveNew()\n%s", 'a'+i, trailing)
			}
			head := f.repo.Commit(decisionBranch, files, "cite long role evidence")
			recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
			o := f.read()
			if len(o.SpreadHead.Candidates) != 2 {
				t.Fatalf("long evidence dropped a candidate: %d candidates", len(o.SpreadHead.Candidates))
			}
			brief, evidence, err := f.arch.SpreadBrief(t.Context(), o.Snapshot)
			if err != nil {
				t.Fatal(err)
			}
			_, rendered, found := strings.Cut(brief, "\nSpread candidate ")
			if !found || len("\nSpread candidate ")+len(rendered) > 64*1024 || !strings.Contains(rendered, "bytes omitted") {
				t.Fatalf("rendered %d bytes without budget or omission accounting", len(rendered))
			}
			if name == "JSON quoting" {
				return
			}
			author := o.SpreadHead.Candidates[1]
			if author.Kind != spread.AuthorDecision || len(author.Sites) != 3 || author.Sites[0].OmittedAfterBytes == 0 {
				t.Fatal("missing clipped first site or its two short successors")
			}
			other := jobstest.SpreadAnswer(o.SpreadHead.Candidates[0], "leave")
			for _, a := range []roles.SpreadAnswer{jobstest.SpreadAnswer(author, "leave"), jobstest.SpreadIssue(author)} {
				problems := spread.ValidateAnswers(evidence, []roles.SpreadAnswer{other, a}, func(answer roles.SpreadAnswer) error {
					_, err := consolidation.SpreadDraft(answer, o.SpreadHead.Candidates, o.PR.Number)
					return err
				})
				if len(problems) > 0 {
					t.Fatalf("%s answer for clipped evidence: %v", a.Decision, problems)
				}
			}
		})
	}
}

// A repeated edit carried through a rename still files once, with the
// immutable evidence and key used in its original judgment.
func TestRepeatedSpreadFilesAfterRename(t *testing.T) {
	h := &script{}
	f, _, callers := spreadFixture(t, h, false, 100)
	delete(callers, "existing.go")
	// The measured diff against main must detect an edited move, in
	// addition to the exact rename between the two PR heads.
	for i := range 8 {
		callers["a.go"] += fmt.Sprintf("var keep%d = %d\n", i, i)
	}
	f.repo.Commit("main", map[string]string{"a.go": callers["a.go"]}, "preserve caller context")
	f.repo.Run(f.repo.Origin, "branch", "-f", decisionBranch, "main")
	for path, text := range callers {
		callers[path] = strings.Replace(text, "resolveOld", "resolveNew", 1)
	}
	oldHead := f.repo.Commit(decisionBranch, callers, "change all resolvers")
	recordSpreadHead(f, decidetest.Implemented(oldHead, 0))
	o := f.read()
	a := jobstest.SpreadIssue(o.SpreadHead.Candidates[0])
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{a})
	f.repo.Run(f.repo.Origin, "checkout", "-q", decisionBranch)
	f.repo.Run(f.repo.Origin, "mv", "a.go", "renamed.go")
	f.repo.Run(f.repo.Origin, "commit", "-m", "rename caller")
	head := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	recordSpreadHead(f, decidetest.RebasedRow(oldHead, head))
	if got := f.read().SpreadHead; len(got.Candidates) != 0 {
		t.Fatalf("rename demanded another judgment: %+v", got)
	}
	squashSpreadHead(t, f)
	created := f.created()
	if len(created) != 1 || !strings.Contains(created[0].Body, `"a.go":3`) {
		t.Fatalf("expected one filing with judged evidence: %+v", created)
	}
	key := issue.SpreadKey(a, 70)
	if paths := f.document().SpreadPaths[70][key]; !slices.Contains(paths, "a.go") {
		t.Fatalf("judged paths = %v", paths)
	}
	merge := f.document().SpreadMerges[70]
	cohort := merge.Cohorts[key]
	if len(cohort) != 1 || cohort[0].Kind != spread.RepeatedEdit {
		t.Fatalf("repeated-edit cohort = %+v", cohort)
	}
	names := cohort[0].Key.Names(merge.Revision)
	if len(names) != 4 || !slices.ContainsFunc(names, func(n spread.Name) bool { return n.Path == "renamed.go" }) {
		t.Fatalf("squash membership = %+v", names)
	}
}

// Reject starting a review for a qualifying unit, using rows measured under
// other path classes, and showing the rows without their issue or new files.
func TestUnitContextAnnotatesDueReview(t *testing.T) {
	for _, tc := range []struct {
		name          string
		due, shown    bool
		incompatible  bool
		missingWindow bool
	}{
		{name: "due", due: true, shown: true},
		{name: "not due"},
		{name: "other path classes", due: true, incompatible: true},
		{name: "no window", due: true, missingWindow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &script{}
			f, head, _ := spreadFixture(t, h, false, 100)
			const branch = "kindling/issue-7"
			if tc.due {
				head = f.repo.Commit(branch, map[string]string{"unit/new.go": "package unit\n"}, "add a file")
			} else {
				f.repo.Run(f.repo.Origin, "branch", "-f", branch, "main")
				head = f.repo.Commit(branch, map[string]string{"unit/new.go": "package unit\n"}, "add a file")
			}
			f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
			f.record(decidetest.Implemented(head, 0))
			before := f.next()

			key := spread.Key{Measure: spread.UnitShare, Path: "unit", Unit: true}
			if !tc.missingWindow {
				paths := f.cfg.Architecture
				if tc.incompatible {
					paths.Code = []string{"other/**"}
				}
				if err := f.spreadRow().Edit(func(d *window.Document) {
					d.Cursor = "window-end"
					d.Summaries = map[string]window.Summary{"window-end": {Paths: paths, Units: []spread.Signal{{Key: key, Count: 90, Denominator: 300, Threshold: 25}}}}
					d.Dispositions = map[string]window.Tracked{window.ID(key): {Key: key, Disposition: spread.Disposition{Issue: 41}}}
				}); err != nil {
					t.Fatal(err)
				}
			}
			document := jobstest.JSON(f.windowDoc())
			o := f.read()
			act := f.derive(o)
			if act.Kind != before.Kind || (act.Kind == decide.ActArchReview) != tc.due {
				t.Fatalf("action = %+v, before the window %+v", act, before)
			}
			if !tc.due {
				return
			}
			h.results = []string{jobstest.JSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{jobstest.SpreadAnswer(o.SpreadHead.Candidates[0], "leave")}})}
			if err := f.judge(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			if last := f.lastAttempt(config.RoleArchitecture); !last.ArchJudgment() || len(h.specs) != 1 {
				t.Fatalf("judgment = %+v, %d calls", last, len(h.specs))
			}
			_, note, shown := strings.Cut(h.specs[0].Text, unitContextHeading)
			if shown != tc.shown {
				t.Fatalf("unit context shown = %t, want %t", shown, tc.shown)
			}
			if shown {
				var got spread.UnitNote
				if err := json.NewDecoder(strings.NewReader(note[strings.IndexByte(note, '{'):])).Decode(&got); err != nil {
					t.Fatal(err)
				}
				if got.End != "window-end" || len(got.Rows) != 1 || got.Rows[0].Issue != 41 || got.Rows[0].Count != 90 || !slices.Equal(got.Rows[0].NewPaths, []string{"unit/new.go"}) {
					t.Fatalf("note = %+v", got)
				}
			}
			if jobstest.JSON(f.windowDoc()) != document {
				t.Fatal("the annotation changed the window's record")
			}
		})
	}
}

// Reject leaving room based on the candidate's stored JSON instead of the
// actual brief, which includes issue excerpts and omits the membership list.
func TestUnitContextUsesRenderedEvidenceBudget(t *testing.T) {
	for _, largeExcerpts := range []bool{false, true} {
		t.Run(fmt.Sprintf("large excerpts=%t", largeExcerpts), func(t *testing.T) {
			h := &script{}
			f, _, _ := spreadFixture(t, h, false, 100)
			head := f.repo.Commit("kindling/issue-7", map[string]string{"unit/new.go": "package unit\n"}, "add a file")
			f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
			f.record(decidetest.Implemented(head, 0))
			key := spread.Key{Measure: spread.UnitShare, Path: "unit", Unit: true}
			if err := f.spreadRow().Edit(func(d *window.Document) {
				d.Cursor = "window-end"
				d.Summaries = map[string]window.Summary{d.Cursor: {
					Paths: f.cfg.Architecture,
					Units: []spread.Signal{{Key: key, Count: 90, Denominator: 300, Threshold: 25}},
				}}
			}); err != nil {
				t.Fatal(err)
			}
			o := f.read()
			c := &o.SpreadHead.Candidates[0]
			if largeExcerpts {
				c.Edit.Before, c.Edit.After = strings.Repeat("x", 6000), strings.Repeat("y", 6000)
				for i := range c.Sites {
					c.Sites[i].Before, c.Sites[i].After = c.Edit.Before, c.Edit.After
				}
				for n := 91; n <= 93; n++ {
					f.add(github.Issue{Number: n, Title: "Repeated edit", Body: "a.go b.go c.go d.go\n" + strings.Repeat("z", 2000)})
				}
			} else {
				c.Paths = append(c.Paths, strings.Repeat("x", spread.MaxEvidenceBytes-300)+".go")
			}
			h.results = []string{jobstest.JSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{jobstest.SpreadAnswer(*c, "leave")}})}
			if err := f.judge(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 1 || !f.lastAttempt(config.RoleArchitecture).ArchJudgment() {
				t.Fatalf("expected one completed review, got %d", len(h.specs))
			}
			const heading = "\n## Repeated edits and author decisions"
			_, evidence, found := strings.Cut(h.specs[0].Text, heading)
			if !found || len(heading)+len(evidence) > spread.MaxEvidenceBytes {
				t.Fatalf("rendered spread evidence uses %d bytes", len(heading)+len(evidence))
			}
			if largeExcerpts {
				if !strings.Contains(evidence, "Possible coverage #93:") || !strings.Contains(evidence, "Evidence 4 at") {
					t.Fatal("the brief lost coverage matches or numbered sites")
				}
			} else if !strings.Contains(evidence, unitContextHeading) {
				t.Fatal("the unrendered membership list crowded out the unit note")
			}
		})
	}
}

func trustedAuthor(login string) bool { return login == "me" || login == "a" || login == "b" }

// approvedPR gives issue 7 an open, approved and delivered pull request.
func (f *headFixture) approvedPR(edit func(dir string)) string {
	f.t.Helper()
	head := controltest.ApprovedPR(f.t, f.repo, f.st, f.gh, edit)
	f.record(decidetest.Implemented(head, 1))
	return head
}

// mergedWithAuthorFollowUp is issue 7 merged under epic 40 with a draft of its
// author's to file.
func mergedWithAuthorFollowUp(t *testing.T) *headFixture {
	t.Helper()
	f := newHeadFixture(t, &script{})
	controltest.AddEpic(f.gh, 40)
	f.edit(func(st *githubtest.State) {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), "h1"
		st.PR, st.Parent = pr, 40
	})
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("claude/sonnet/medium"), decidetest.WithHead("h1"), decidetest.WithStarted(started)))
	controltest.PostDrafts(t, f.st, f.gh, 7, started, filingtest.LeaseDraft())
	return f
}

// A fix round offers only surviving consolidations, under the identifiers its
// author reports them by.
func TestOptionalConsolidationsOfferOnlySurvivors(t *testing.T) {
	f := newHeadFixture(t, &script{})
	const reusable = "// Reuse the existing name resolver"
	in := decidetest.DuplicateInstance()
	id := consolidation.Key("b.go\x00"+reusable, in.What)
	f.repo.Commit("main", map[string]string{"a.go": "package fixture\n\nfunc name() {}\n"}, "existing resolver")
	const branch = "kindling/issue-7"
	const retained = "package fixture\n\n" + reusable + "\n// Independent display\n// Large duplicate\n// Needs an unchanged file\n"
	earlier := f.repo.Commit(branch, map[string]string{"b.go": retained + "// Removed duplicate\n"}, "judged head")
	head := f.repo.Commit(branch, map[string]string{"b.go": retained, "c.txt": "fixture\n"}, "remove obsolete caller")
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.Head.Ref = branch
	})
	instance := func(line int, what, decision string) ledger.Instance {
		other := decidetest.DuplicateInstance()
		other.Added.Line, other.What, other.Decision = line, what, decision
		return other
	}
	f.record(ledger.Attempt{
		Role:    config.RoleArchitecture,
		Head:    earlier,
		Started: decidetest.PlanStarted,
		Outcome: ledger.OutcomeStructured,
		PR:      70,
		Instances: []ledger.Instance{
			in,
			instance(4, "Keep display separate", ledger.DecisionLeave),
			instance(5, "Share the large duplicate", ledger.DecisionIssue),
			repairInstance(instance(6, "Needs an unchanged file", ledger.DecisionConsolidate), "func name("),
			instance(7, "Join the removed duplicate", ledger.DecisionConsolidate),
		},
	}, decidetest.Implemented(head, 0))
	o := f.read()
	b := brief.New("")

	if err := f.heads.WriteOptional(t.Context(), b, o.Snapshot); err != nil {
		t.Fatal(err)
	}

	text, _ := b.Turn()
	_, optional, ok := strings.Cut(text, "## Optional consolidations")
	if !ok {
		t.Fatalf("brief lacks the optional section:\n%s", text)
	}
	for _, want := range []string{"do not block", "only exception", `- "b.go"`, `- "c.txt"`, id, issue.ShortSHA(earlier), in.What} {
		if !strings.Contains(optional, want) {
			t.Errorf("optional section lacks %q:\n%s", want, optional)
		}
	}
	for _, unwanted := range []string{"Keep display separate", "Share the large duplicate", "Needs an unchanged file", "Join the removed duplicate", `- "a.go"`} {
		if strings.Contains(optional, unwanted) {
			t.Errorf("optional section includes %q:\n%s", unwanted, optional)
		}
	}
}
