package observe_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/architecture"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/recheck"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/review/spread"
)

// movedArchitecture reads the architectural facts of a head in a real
// repository under cfg.
type movedArchitecture struct {
	repo   *gitwstest.Repo
	cfg    *config.Config
	reader *observe.Reader
}

func newMovedArchitecture(t *testing.T, architecture config.Architecture) *movedArchitecture {
	t.Helper()
	m := &movedArchitecture{repo: gitwstest.NewRepo(t), cfg: &config.Config{Architecture: architecture, Spread: spread.Defaults()}}
	cfg := func() *config.Config { return m.cfg }
	ref := func() string { return "origin/main" }
	log := slog.New(slog.DiscardHandler)
	_, gh := controltest.NewGitHub(t, &githubtest.State{})
	m.reader = &observe.Reader{
		Config:        cfg,
		Git:           m.repo.WS,
		DefaultRef:    ref,
		Consolidation: consolidation.New(cfg, ref, log, m.repo.WS, gh, nil, func(string) bool { return true }),
	}
	return m
}

func (m *movedArchitecture) read(t *testing.T, head string, records issue.PullRequestRecords, attempts ...ledger.Attempt) observe.Observation {
	t.Helper()
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{
		Issue:  decidetest.OpenIssue(),
		PR:     githubtest.OpenPR(head, true),
		CI:     issue.CISuccess,
		Ledger: ledger.Ledger{Attempts: attempts},
	}}}
	if err := m.reader.ReadArchitecture(t.Context(), &o, records); err != nil {
		t.Fatal(err)
	}
	return o
}

func (m *movedArchitecture) configure(edit func(*config.Config)) { edit(m.cfg) }

func (m *movedArchitecture) derive(o observe.Observation) decide.Action {
	c := decide.Cascade{Jobs: decide.Jobs{
		Scout:      &scout.Job{},
		ArchReview: &architecture.Job{},
		Review:     &reviewjob.Job{},
		Recheck:    &recheck.Job{},
	}}
	c.Rules = decide.RulesFrom(m.cfg, "main")
	c.Rules.Limits = decidetest.Limits
	c.Rules.NoRequirementJudge, c.Rules.NoDiagnoser = false, false
	return c.Derive(o.Facts)
}

func movedCandidate() issue.Candidate {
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

// Unjudged reports must survive both a clean rebase and a comment-only CI fix.
// A carried report must use current line numbers rather than its old offsets.
func TestObserveArchitectureCarriesPendingScout(t *testing.T) {
	f := newMovedArchitecture(t, config.Architecture{})
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{Code: []string{"**/*.go"}, Comments: []string{"//"}, MinAdded: 1}
	})
	const branch = "kindling/issue-7"
	const pkg = "package example\n\n"
	const existing = "func repoName() string { return \"repo\" }\n"
	const added = "func projectName() string { return \"repo\" }\n"
	f.repo.Commit("main", map[string]string{"a.go": pkg + existing}, "existing code")
	head := f.repo.Commit(branch, map[string]string{"b.go": pkg + added}, "duplicate code")
	fix := f.repo.Commit(branch, map[string]string{"b.go": pkg + "// Required documentation.\n" + added}, "fix comment check")
	f.repo.Commit("main", map[string]string{"a.go": pkg + "// Document existing code.\n" + existing}, "advance default")
	rebased := f.repo.Commit("rebased", map[string]string{"b.go": pkg + "// Required documentation.\n" + added}, "preserve fix on new base")
	removed := f.repo.Commit(branch, map[string]string{"b.go": pkg + "// Required documentation.\n"}, "remove duplicate")
	f.repo.Fetch()

	scout := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(head), decidetest.WithStarted(decidetest.PlanStarted))
	scout.Trigger = issue.ScoutAdded
	scout.Candidates = 1
	judged := ledger.Attempt{Role: config.RoleArchitecture, Head: head, Started: decidetest.PlanStarted.Add(time.Minute), Outcome: ledger.OutcomeRestructure, Instances: []ledger.Instance{decidetest.DuplicateInstance()}}
	answerScout := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(fix), decidetest.WithStarted(decidetest.PlanStarted.Add(2*time.Minute)))
	answerScout.Trigger = issue.ScoutConsolidate
	rebase := decidetest.RebasedRow(fix, rebased)
	report := issue.ScoutReport{Head: head, Started: scout.Started, Candidates: []issue.Candidate{movedCandidate()}}
	withCandidates := answerScout
	withCandidates.Candidates = 1
	candidate := movedCandidate()
	candidate.Added.Line = 4
	answerReport := issue.ScoutReport{Head: fix, Started: withCandidates.Started, Candidates: []issue.Candidate{candidate}}
	replacement := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(removed), decidetest.WithStarted(decidetest.PlanStarted.Add(2*time.Minute)))
	replacement.Trigger = issue.ScoutUnrecorded
	records := []issue.DisplayRecord[issue.ScoutReport]{{Value: report}}
	for _, tt := range []struct {
		name, head string
		attempts   []ledger.Attempt
		records    []issue.DisplayRecord[issue.ScoutReport]
		siteLine   int
		want       decide.ActionKind
	}{
		{"CI fix after nonempty scout", fix, []ledger.Attempt{scout, decidetest.Implemented(fix, 0)}, records, 3, decide.ActArchReview},
		{"rebase after empty consolidation scout", rebased, []ledger.Attempt{scout, judged, answerScout, rebase}, nil, 0, decide.ActReview},
		{"rebase after nonempty consolidation scout", rebased, []ledger.Attempt{scout, judged, withCandidates, rebase}, []issue.DisplayRecord[issue.ScoutReport]{{Value: answerReport}}, 4, decide.ActArchReview},
		{"removed range needs a replacement report", removed, []ledger.Attempt{scout}, records, 0, decide.ActScout},
		{"replacement search with no findings", removed, []ledger.Attempt{scout, replacement}, records, 0, decide.ActReview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observe.Observation{
				Facts: decide.Facts{
					Snapshot: issue.Snapshot{
						Issue:  decidetest.OpenIssue(),
						PR:     githubtest.OpenPR(tt.head, true),
						CI:     issue.CISuccess,
						Ledger: ledger.Ledger{Attempts: tt.attempts},
					},
				},
			}
			if err := f.reader.ReadArchitecture(t.Context(), &o, issue.PullRequestRecords{Scouts: tt.records}); err != nil {
				t.Fatal(err)
			}
			act := f.derive(o)
			if act.Kind != tt.want || o.AddedSince != 0 {
				t.Fatalf("next action = %s, added = %d, want %s after no code additions", act.Kind, o.AddedSince, tt.want)
			}
			if tt.want == decide.ActScout && decidetest.ScoutOf(act.Job).Trigger != issue.ScoutUnrecorded {
				t.Fatalf("scout trigger = %s, want report replacement", decidetest.ScoutOf(act.Job).Trigger)
			}
			if tt.want != decide.ActArchReview {
				return
			}
			if o.ScoutReport == nil || o.ScoutReport.Head != tt.head {
				t.Fatalf("report = %+v, want current head", o.ScoutReport)
			}
			if tt.siteLine == 0 {
				if len(o.ScoutReport.Candidates) != 0 {
					t.Fatalf("report = %+v, want no candidates", o.ScoutReport)
				}
			} else if cs := o.ScoutReport.Candidates; len(cs) != 1 || cs[0].Added.Line != 4 || cs[0].Sites[0].At.Line != tt.siteLine {
				t.Errorf("carried candidates = %+v, want added line 4 and existing line %d", cs, tt.siteLine)
			}
		})
	}
}

// Reject dropping the compatibility path for a judgment already in the store.
func TestStoredRestructureStillRendersAndProceeds(t *testing.T) {
	f := newMovedArchitecture(t, config.Architecture{})
	head := f.repo.Commit("kindling/issue-7", map[string]string{"b.go": "package fixture\n\n// Added\n"}, "first change")
	f.repo.Fetch()
	stored := ledger.Attempt{Role: config.RoleArchitecture, Head: head, Outcome: ledger.OutcomeRestructure, Detail: "Reuse the existing resolver.", Instances: []ledger.Instance{decidetest.DuplicateInstance()}}

	o := f.read(t, head, issue.PullRequestRecords{}, decidetest.Implemented(head, 1), stored)

	if record := issue.RenderArchitecture(stored); !strings.Contains(record, "Reuse the existing resolver.") || !strings.Contains(record, "**consolidate**") {
		t.Errorf("stored judgment rendered as %q", record)
	}
	if act := f.derive(o); act.Kind != decide.ActReview {
		t.Errorf("action = %+v, want correctness review", act)
	}
}

// Recounting the full change after either a documentation-only fix or a
// clean rebase would scout the original addition again.
func TestObserveArchitectureKeepsScoutedChange(t *testing.T) {
	f := newMovedArchitecture(t, config.Architecture{})
	f.configure(func(c *config.Config) { c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1} })
	head := f.repo.Commit("kindling/issue-7", map[string]string{"a.go": "package example\n"}, "add code")
	fix := f.repo.Commit("kindling/issue-7", map[string]string{"docs/fix.md": "notes\n"}, "fix documentation")
	f.repo.Commit("main", map[string]string{"base.txt": "base changed\n"}, "advance default")
	rebased := f.repo.Commit("rebased", map[string]string{
		"a.go":        "package example\n",
		"docs/fix.md": "notes\n",
	}, "preserve the change on the new base")
	scout := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(head))
	scout.Trigger = issue.ScoutAdded
	f.repo.Fetch()
	for _, tt := range []struct {
		head     string
		attempts []ledger.Attempt
	}{
		{fix, []ledger.Attempt{scout, decidetest.Implemented(fix, 0)}},
		{rebased, []ledger.Attempt{scout, decidetest.RebasedRow(head, rebased)}},
	} {
		o := observe.Observation{
			Facts: decide.Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR(tt.head, true),
					CI:     issue.CISuccess,
					Ledger: ledger.Ledger{Attempts: tt.attempts},
				},
			},
		}
		if err := f.reader.ReadArchitecture(t.Context(), &o, issue.PullRequestRecords{}); err != nil {
			t.Fatal(err)
		}
		if got := f.derive(o); got.Kind != decide.ActReview {
			t.Errorf("next action for %s = %s, want review", tt.head, got.Kind)
		}
	}
}

// A judgment with no duplication record still settles the search. Code added
// across unscouted heads still accumulates toward the scout floor.
func TestObserveArchitectureAfterDuplicationRecords(t *testing.T) {
	f := newMovedArchitecture(t, config.Architecture{})
	const marker = "Deliberate duplication:"
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{Code: []string{"**/*.go"}, Comments: []string{"//"}, MinAdded: 1, Marker: marker}
	})
	const branch = "kindling/issue-7"
	const existing = "package example\n\nfunc repoName() string { return \"repo\" }\n"
	const added = "package example\n\nfunc projectName() string { return \"repo\" }\n"
	const markedAdded = added + "\n// " + marker + " see a.go.\n"
	f.repo.Commit("main", map[string]string{"a.go": existing}, "existing code")
	head := f.repo.Commit(branch, map[string]string{"b.go": added}, "code to scout")
	oneMark := f.repo.Commit(branch, map[string]string{"b.go": markedAdded}, "record added site")
	bothMarks := f.repo.Commit(branch, map[string]string{"a.go": existing + "\n// " + marker + " see b.go.\n"}, "record existing site")
	oneLine := f.repo.Commit(branch, map[string]string{"b.go": markedAdded + "// package information\nvar alias = projectName // inline comment\n"}, "add one code line")
	twoLines := f.repo.Commit(branch, map[string]string{"b.go": markedAdded + "// package information\nvar alias = projectName // inline comment\nvar name = alias\n"}, "add another code line")
	f.repo.Fetch()

	in := decidetest.DuplicateInstance()
	in.Decision = ledger.DecisionLeave
	scout := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(head))
	scout.Trigger = issue.ScoutAdded
	scout.Candidates = 1
	for _, tt := range []struct {
		name, head, judgment string
		floor, added         int
		want                 decide.ActionKind
	}{
		{"one missing mark proceeds to correctness review", oneMark, ledger.OutcomeStructured, 1, 0, decide.ActReview},
		{"both marks present", bothMarks, ledger.OutcomeStructured, 1, 0, decide.ActReview},
		{"both marks after restructuring judgment", bothMarks, ledger.OutcomeRestructure, 1, 0, decide.ActReview},
		{"one code line", oneLine, ledger.OutcomeStructured, 1, 1, decide.ActScout},
		{"one line below the floor", oneLine, ledger.OutcomeStructured, 2, 1, decide.ActReview},
		{"two lines across heads", twoLines, ledger.OutcomeStructured, 2, 2, decide.ActScout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f.configure(func(c *config.Config) { c.Architecture.MinAdded = tt.floor })
			judged := ledger.Attempt{Role: config.RoleArchitecture, Head: head, Outcome: tt.judgment, Instances: []ledger.Instance{in}}
			o := observe.Observation{
				Facts: decide.Facts{
					Snapshot: issue.Snapshot{
						Issue:  decidetest.OpenIssue(),
						PR:     githubtest.OpenPR(tt.head, true),
						CI:     issue.CISuccess,
						Ledger: ledger.Ledger{Attempts: []ledger.Attempt{scout, judged, decidetest.Implemented(tt.head, 0)}},
					},
				},
			}
			if err := f.reader.ReadArchitecture(t.Context(), &o, issue.PullRequestRecords{}); err != nil {
				t.Fatal(err)
			}
			if o.AddedSince != tt.added {
				t.Fatalf("addedSince = %d, want %d", o.AddedSince, tt.added)
			}
			act := f.derive(o)
			if act.Kind != tt.want || tt.want == decide.ActScout && decidetest.ScoutOf(act.Job).Trigger != issue.ScoutAdded {
				t.Errorf("next action = %+v, want %s", act, tt.want)
			}
		})
	}
}
