package control

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
)

func duplicateCandidate() Candidate {
	return Candidate{
		Added: Range{Path: "b.go", Line: 3, Lines: 1},
		Does:  "resolve the repository name",
		Sites: []Site{{
			At:   Range{Path: "a.go", Line: 3, Lines: 1},
			Does: "resolve the repository name", Used: "used by status", Differs: "same name from the same input",
		}},
	}
}

func duplicateInstance() Instance {
	return Instance{
		What: "resolve the repository name", Added: Location{Path: "b.go", Line: 3},
		Existing: []Location{{Path: "a.go", Line: 3}},
		Relation: "duplicate", Risk: "present",
		Divergence: "A renamed repository would be displayed under its old name by one caller.",
		Cost:       "Call the existing function.", Decision: decisionConsolidate, Reason: "Both callers need the current name.",
	}
}

// Checking that a file exists is insufficient: the cited ranges must match
// the side of the diff they claim to describe and the design must be in docs.
func TestValidateCandidates(t *testing.T) {
	lines := map[string]int{"a.go": 5, "b.go": 5, "docs/design.md": 2}
	added := map[string]map[int]bool{"b.go": {3: true}, "a.go": {5: true}}
	docs := map[string]bool{"docs/design.md": true}
	for _, tt := range []struct {
		name string
		edit func(*Candidate)
		want []string
	}{
		{"valid", func(c *Candidate) { c.Designs = []Location{{Path: "docs/design.md", Line: 2}} }, nil},
		{"range beyond file", func(c *Candidate) { c.Sites[0].At.Lines = 4 }, []string{"candidates[0].sites[0].at: use a range of 1 to 40 lines inside the file"}},
		{"site edited in part", func(c *Candidate) { c.Sites[0].At.Lines = 3 }, nil},
		{"site wholly added", func(c *Candidate) { c.Sites[0].At.Line = 5 }, []string{
			"candidates[0].sites[0].at: the site must include a line the change did not add",
			"added lines in `a.go`: 5",
		}},
		{"added range edited in part", func(c *Candidate) { c.Added = Range{Path: "b.go", Line: 2, Lines: 3} }, nil},
		{"added range outside change", func(c *Candidate) { c.Added.Line = 4 }, []string{"candidates[0].added: the range must include an added line"}},
		{"site is the added range", func(c *Candidate) {
			c.Added = Range{Path: "a.go", Line: 4, Lines: 2}
			c.Sites[0].At = c.Added
		}, []string{
			"candidates[0].sites[0].at: the site must not overlap the candidate's added range",
			"added lines in `a.go`: 5",
		}},
		{"site beside the added range", func(c *Candidate) {
			c.Added = Range{Path: "a.go", Line: 5, Lines: 1}
			c.Sites[0].At = Range{Path: "a.go", Line: 3, Lines: 2}
		}, nil},
		{"design outside docs", func(c *Candidate) { c.Designs = []Location{{Path: "a.go", Line: 1}} }, []string{"candidates[0].designs[0]: cite an existing line in configured documentation"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := duplicateCandidate()
			tt.edit(&c)
			kept, problems := validateCandidates(lines, added, docs, []Candidate{c})
			if len(tt.want) == 0 {
				if len(problems) != 0 || !reflect.DeepEqual(kept, []Candidate{c}) {
					t.Fatalf("kept = %+v, problems = %v, want the candidate and no problems", kept, problems)
				}
				return
			}
			if len(kept) != 0 {
				t.Errorf("kept = %+v, want no candidates", kept)
			}
			for _, want := range tt.want {
				if !slices.Contains(problems, want) {
					t.Errorf("problems = %v, missing %q", problems, want)
				}
			}
		})
	}
	t.Run("keep only the valid site", func(t *testing.T) {
		valid := duplicateCandidate()
		mixed := duplicateCandidate()
		invalid := mixed.Sites[0]
		invalid.At.Line = 5
		mixed.Sites = []Site{invalid, mixed.Sites[0]}
		reported := []Candidate{mixed}
		kept, problems := validateCandidates(lines, added, docs, reported)
		if len(problems) != 0 || !reflect.DeepEqual(kept, []Candidate{valid}) {
			t.Fatalf("kept = %+v, problems = %v, want only the valid site and no problems", kept, problems)
		}
		if len(reported[0].Sites) != 2 || reported[0].Sites[0].At != invalid.At {
			t.Errorf("validation changed the reported sites: %+v", reported[0].Sites)
		}
	})
	t.Run("drop a candidate with no valid site", func(t *testing.T) {
		valid, invalid := duplicateCandidate(), duplicateCandidate()
		invalid.Added = Range{Path: "a.go", Line: 4, Lines: 2}
		invalid.Sites[0].At = invalid.Added
		kept, problems := validateCandidates(lines, added, docs, []Candidate{valid, invalid})
		if len(problems) != 0 || !reflect.DeepEqual(kept, []Candidate{valid}) {
			t.Fatalf("kept = %+v, problems = %v, want only the valid candidate and no problems", kept, problems)
		}
	})
	t.Run("shape problems refuse a report with droppable sites", func(t *testing.T) {
		mixed, malformed := duplicateCandidate(), duplicateCandidate()
		invalid := mixed.Sites[0]
		invalid.At.Line = 5
		mixed.Sites = append(mixed.Sites, invalid)
		malformed.Does = ""
		kept, problems := validateCandidates(lines, added, docs, []Candidate{mixed, malformed})
		if len(kept) != 0 || !slices.Contains(problems, "candidates[1].does: describe the responsibility in one line") {
			t.Fatalf("kept = %+v, problems = %v, want refusal naming the malformed candidate", kept, problems)
		}
	})
	candidates := slices.Repeat([]Candidate{duplicateCandidate()}, 16)
	if kept, problems := validateCandidates(lines, added, docs, candidates); len(kept) != 0 || len(problems) == 0 {
		t.Fatal("accepted sixteen candidates")
	}
}

// A decision requires an existing line from the report and compatible risk.
// Earlier judgments only allow a later review to repeat a consolidation.
func TestValidateInstances(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*instanceCheck, *Instance)
		want string
	}{
		{"valid", func(*instanceCheck, *Instance) {}, ""},
		{"outside site", func(_ *instanceCheck, in *Instance) { in.Existing[0].Line = 4 }, "instances[0].existing[0]"},
		{"no risk", func(_ *instanceCheck, in *Instance) { in.Risk = "none" }, "requires latent or present risk"},
		{"no revisit", func(_ *instanceCheck, in *Instance) { in.Decision = decisionLeave }, "leave needs a revisit"},
		{"reopening settled code", func(v *instanceCheck, in *Instance) {
			v.since = map[string]map[int]bool{"b.go": {4: true}}
			prior := *in
			prior.Decision = decisionLeave
			v.earlier = []Instance{prior}
		}, "since the earlier judgment"},
		{"repeated consolidation", func(v *instanceCheck, in *Instance) {
			v.since = map[string]map[int]bool{}
			v.earlier = []Instance{*in}
			v.sites = nil
		}, ""},
		{"unreported location in repeated consolidation", func(v *instanceCheck, in *Instance) {
			v.earlier = []Instance{{Decision: decisionConsolidate, Added: in.Added, Existing: []Location{{Path: "a.go", Line: 4}}}}
			v.sites = nil
		}, "instances[0].existing[0]"},
		{"reopening a decision on the same head", func(v *instanceCheck, in *Instance) {
			prior := *in
			prior.Decision = decisionLeave
			v.judgedOnHead = []Instance{prior}
		}, "already has an architectural decision"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := instanceCheck{
				lines: map[string]int{"a.go": 5, "b.go": 5},
				added: map[string]map[int]bool{"b.go": {3: true}},
				sites: []Range{{Path: "a.go", Line: 3, Lines: 1}},
			}
			in := duplicateInstance()
			tt.edit(&v, &in)
			got := validateInstances(v, archResult{Status: "judged", Instances: []Instance{in}})
			if tt.want == "" && len(got) != 0 || tt.want != "" && !strings.Contains(strings.Join(got, "\n"), tt.want) {
				t.Fatalf("refusals = %v, want %q", got, tt.want)
			}
		})
	}
	if got := validateInstances(instanceCheck{}, archResult{Status: outcomeMore, More: "Search for the default name"}); len(got) == 0 {
		t.Fatal("accepted more after a wider search")
	}
}

// Reject a missing scout handoff, a consolidation sent back for a fix, and a
// leave decision that still requires markers in the files.
func TestArchitecturalReviewOfDuplicate(t *testing.T) {
	const added = "func projectName() string { return \"repo\" }\n"
	const existing = "func repoName() string { return \"repo\" }\n"

	for _, decision := range []string{decisionConsolidate, decisionLeave} {
		t.Run(decision, func(t *testing.T) {
			valid := duplicateCandidate()
			invalid := duplicateCandidate()
			invalid.Sites[0].At.Line = 40
			in := duplicateInstance()
			in.Decision, in.Revisit = decision, "A third implementation of the same contract appears."
			h := &scriptedReviewer{results: []string{
				mustJSON(scoutResult{Searched: []string{"name"}, Candidates: []Candidate{invalid}}),
				mustJSON(scoutResult{Searched: []string{"name"}, Candidates: []Candidate{valid}}),
				mustJSON(archResult{Status: "judged", Summary: "The two name resolvers overlap.", Instances: []Instance{in}}),
			}}
			f := newFixture(t)
			f.fakeDelivery(h)
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, Comments: []string{"//"}, MinAdded: 1, Marker: "Deliberate duplication:"}
			})
			f.configure(func(c *config.Config) {
				c.Roles = map[string]config.RoleSpec{
					config.RoleScout:        {Profiles: []string{"two/c/low"}},
					config.RoleArchitecture: {Profiles: []string{"two/author/low", "two/c/low"}},
				}
				c.Models = map[string]config.Model{
					"two/author": {ID: "author", Family: "author"},
					"two/c":      {ID: "review", Family: "independent"},
				}
			})
			f.repo.commit("main", map[string]string{"a.go": "package example\n\n" + existing}, "existing responsibility")
			head := f.repo.commit("kindling/issue-7", map[string]string{"b.go": "package example\n\n" + added}, "duplicate responsibility")
			f.edit(func(st *ghState) {
				st.PR = openPR(head, true)
				st.PR.Head.Ref = "kindling/issue-7"
			})
			author := implemented(head, 0)
			author.Profile = "two/author/low"
			f.record(author)

			ctx := context.Background()
			observe := func() observed {
				t.Helper()
				o, err := f.s.observe(ctx, 7)
				if err != nil {
					t.Fatal(err)
				}
				return o
			}
			o := observe()
			act := derive(o, f.s.config().Limits)
			if act.kind != actScout {
				t.Fatalf("first action = %v, want scout", act)
			}
			if err := f.s.scoutJob(ctx, o, act); err != nil {
				t.Fatal(err)
			}
			o = observe()
			if o.scout == nil || o.scout.Candidates != 1 || o.scoutReport == nil {
				t.Fatalf("scouted attempt = %+v, report = %+v", o.scout, o.scoutReport)
			}
			if len(h.specs) != 2 || h.specs[1].Resume != "s1" || !strings.Contains(h.specs[1].Brief, "candidates[0].sites[0].at") {
				t.Fatalf("scout did not resume to repair the out-of-file range: %+v", h.specs)
			}
			if act = derive(o, f.s.config().Limits); act.kind != actArchReview {
				t.Fatalf("second action = %v, want architecture review", act)
			}
			profile, err := f.s.independentProfile(o, config.RoleArchitecture, "")
			if err != nil || profile != "two/c/low" {
				t.Fatalf("architecture profile = %q, %v", profile, err)
			}
			if err := f.s.archReviewJob(ctx, o, profile); err != nil {
				t.Fatal(err)
			}

			brief := h.specs[2].Brief
			for _, excerpt := range []string{added, existing} {
				fenced := "```\n" + excerpt + "```"
				if !strings.Contains(brief, fenced) {
					t.Errorf("brief lacks exact excerpt %q", excerpt)
				}
			}
			for _, kind := range []string{kindScout, kindArchitecture} {
				if !slices.ContainsFunc(f.state().Comments[70], func(c github.Comment) bool {
					return strings.Contains(c.Body, markerPrefix(kind))
				}) {
					t.Errorf("PR lacks the %s comment", kind)
				}
			}

			o = observe()
			act = derive(o, f.s.config().Limits)
			if o.arch == nil || o.arch.Outcome != outcomeStructured || act.kind != actReview {
				t.Fatalf("architecture = %+v, next action = %+v, want recorded judgment and correctness review", o.arch, act)
			}
			if !slices.Equal(o.arch.JudgedLines, []string{strings.TrimSpace(added)}) {
				t.Errorf("stored added lines = %q, want the judged line for filing after a rebase", o.arch.JudgedLines)
			}
			if len(f.commentsOn(70, "**"+decision+"**")) != 1 {
				t.Errorf("PR lacks the published %s decision", decision)
			}
		})
	}
}

// Reject repairing a usable report or sending the reviewer a dropped site.
// If no site survives, the repair brief must identify the added ranges.
func TestScoutSiteFiltering(t *testing.T) {
	const pkg = "package example\n\n"
	const existing = "func repoName() string { return \"repo\" }\n"
	const added = "func projectName() string { return \"repo\" }\n"
	const droppedExcerpt = "var newlyAddedSite = true\n"
	for _, tc := range []struct {
		name   string
		repair bool
	}{
		{name: "review the surviving candidate"},
		{name: "repair when no candidate survives", repair: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valid, invalid := duplicateCandidate(), duplicateCandidate()
			invalid.Sites[0].At = Range{Path: "b.go", Line: 5, Lines: 1}
			otherSite := invalid.Sites[0]
			otherSite.At = Range{Path: "a.go", Line: 4, Lines: 1}
			invalid.Sites = append(invalid.Sites, otherSite)
			report := scoutResult{Searched: []string{"name"}, Candidates: []Candidate{valid, invalid}}
			next := mustJSON(archResult{Status: "judged", Summary: "The existing resolver was reviewed."})
			if tc.repair {
				report.Candidates = []Candidate{invalid}
				next = mustJSON(scoutResult{Searched: report.Searched, Candidates: []Candidate{}})
			}
			h := &scriptedReviewer{results: []string{mustJSON(report), next}}
			f := newFixture(t)
			f.fakeDelivery(h)
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1}
				c.Roles = map[string]config.RoleSpec{config.RoleScout: {Profiles: []string{"two/c/low"}}}
			})
			const stable = "var stable = true\n"
			f.repo.commit("main", map[string]string{"a.go": pkg + existing, "b.go": pkg + stable}, "existing code")
			head := f.repo.commit("kindling/issue-7", map[string]string{
				"a.go": pkg + existing + "var anotherAddedSite = true\n",
				"b.go": pkg + added + stable + droppedExcerpt + "var alsoNew = true\n",
			}, "add another resolver")
			f.edit(func(st *ghState) {
				st.PR = openPR(head, true)
				st.PR.Head.Ref = "kindling/issue-7"
			})
			f.record(implemented(head, 0))

			ctx := context.Background()
			observe := func() observed {
				t.Helper()
				o, err := f.s.observe(ctx, 7)
				if err != nil {
					t.Fatal(err)
				}
				return o
			}
			o := observe()
			act := derive(o, f.s.config().Limits)
			if act.kind != actScout {
				t.Fatalf("first action = %+v, want scout", act)
			}
			if err := f.s.scoutJob(ctx, o, act); err != nil {
				t.Fatal(err)
			}
			if tc.repair {
				if len(h.specs) != 2 || h.specs[1].Resume != "s1" {
					t.Fatalf("scout ran %d turns, want one scout turn and one resumed repair", len(h.specs))
				}
				for _, want := range []string{"candidates[0].sites[0].at", "added lines in `a.go`: 4", "added lines in `b.go`: 3, 5-6"} {
					if !strings.Contains(h.specs[1].Brief, want) {
						t.Errorf("repair brief lacks %q: %s", want, h.specs[1].Brief)
					}
				}
				if attempt := f.lastAttempt(config.RoleScout); attempt.Outcome != outcomeDone || attempt.Refused || attempt.Candidates != 0 {
					t.Errorf("repaired scout attempt = %+v, want an accepted empty report", attempt)
				}
				return
			}

			o = observe()
			if o.scout == nil || o.scout.Refused || o.scout.Detail != "" || o.scout.Candidates != 1 {
				t.Fatalf("scout attempt = %+v, want one candidate without a refusal or detail", o.scout)
			}
			if o.scoutReport == nil || !reflect.DeepEqual(o.scoutReport.Candidates, []Candidate{valid}) {
				t.Fatalf("stored report = %+v, want only the valid candidate", o.scoutReport)
			}
			if act = derive(o, f.s.config().Limits); act.kind != actArchReview {
				t.Fatalf("next action = %+v, want architecture review", act)
			}
			if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 2 || h.specs[1].Resume != "" {
				t.Fatalf("harness ran %d turns, want one scout and one architecture turn", len(h.specs))
			}
			brief := h.specs[1].Brief
			if !strings.Contains(brief, "```\n"+existing+"```") || strings.Contains(brief, droppedExcerpt) {
				t.Errorf("architecture brief must show the valid site and omit the dropped site: %s", brief)
			}
		})
	}
}

// Unjudged reports must survive both a clean rebase and a comment-only CI fix.
// A carried report must use current line numbers rather than its old offsets.
func TestObserveArchitectureCarriesPendingScout(t *testing.T) {
	f := newFixture(t)
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{Code: []string{"**/*.go"}, Comments: []string{"//"}, MinAdded: 1}
	})
	const branch = "kindling/issue-7"
	const pkg = "package example\n\n"
	const existing = "func repoName() string { return \"repo\" }\n"
	const added = "func projectName() string { return \"repo\" }\n"
	f.repo.commit("main", map[string]string{"a.go": pkg + existing}, "existing code")
	head := f.repo.commit(branch, map[string]string{"b.go": pkg + added}, "duplicate code")
	fix := f.repo.commit(branch, map[string]string{"b.go": pkg + "// Required documentation.\n" + added}, "fix comment check")
	f.repo.commit("main", map[string]string{"a.go": pkg + "// Document existing code.\n" + existing}, "advance default")
	rebased := f.repo.commit("rebased", map[string]string{"b.go": pkg + "// Required documentation.\n" + added}, "preserve fix on new base")
	removed := f.repo.commit(branch, map[string]string{"b.go": pkg + "// Required documentation.\n"}, "remove duplicate")
	f.repo.fetch()

	scout := doneRow(config.RoleScout, withHead(head), withStarted(planStarted))
	scout.Trigger = scoutAdded
	scout.Candidates = 1
	judged := Attempt{Role: config.RoleArchitecture, Head: head, Started: planStarted.Add(time.Minute), Outcome: outcomeRestructure, Instances: []Instance{duplicateInstance()}}
	answerScout := doneRow(config.RoleScout, withHead(fix), withStarted(planStarted.Add(2*time.Minute)))
	answerScout.Trigger = scoutConsolidate
	rebase := rebasedRow(fix, rebased)
	report := scoutReport{Head: head, Started: scout.Started, Candidates: []Candidate{duplicateCandidate()}}
	withCandidates := answerScout
	withCandidates.Candidates = 1
	candidate := duplicateCandidate()
	candidate.Added.Line = 4
	answerReport := scoutReport{Head: fix, Started: withCandidates.Started, Candidates: []Candidate{candidate}}
	replacement := doneRow(config.RoleScout, withHead(removed), withStarted(planStarted.Add(2*time.Minute)))
	replacement.Trigger = scoutUnrecorded
	records := []displayRecord[scoutReport]{{Value: report}}
	for _, tt := range []struct {
		name, head string
		attempts   []Attempt
		records    []displayRecord[scoutReport]
		siteLine   int
		want       actionKind
	}{
		{"CI fix after nonempty scout", fix, []Attempt{scout, implemented(fix, 0)}, records, 3, actArchReview},
		{"rebase after empty consolidation scout", rebased, []Attempt{scout, judged, answerScout, rebase}, nil, 0, actReview},
		{"rebase after nonempty consolidation scout", rebased, []Attempt{scout, judged, withCandidates, rebase}, []displayRecord[scoutReport]{{Value: answerReport}}, 4, actArchReview},
		{"removed range needs a replacement report", removed, []Attempt{scout}, records, 0, actScout},
		{"replacement search with no findings", removed, []Attempt{scout, replacement}, records, 0, actReview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{
				issue: openIssue(), pr: openPR(tt.head, true), ci: ciSuccess,
				ledger: Ledger{Attempts: tt.attempts},
			}
			if err := f.s.observeArchitecture(context.Background(), &o, pullRequestRecords{Scouts: tt.records}); err != nil {
				t.Fatal(err)
			}
			act := derive(o, testLimits)
			if act.kind != tt.want || o.addedSince != 0 {
				t.Fatalf("next action = %s, added = %d, want %s after no code additions", act.kind, o.addedSince, tt.want)
			}
			if tt.want == actScout && act.scout.trigger != scoutUnrecorded {
				t.Fatalf("scout trigger = %s, want report replacement", act.scout.trigger)
			}
			if tt.want != actArchReview {
				return
			}
			if o.scoutReport == nil || o.scoutReport.Head != tt.head {
				t.Fatalf("report = %+v, want current head", o.scoutReport)
			}
			if tt.siteLine == 0 {
				if len(o.scoutReport.Candidates) != 0 {
					t.Fatalf("report = %+v, want no candidates", o.scoutReport)
				}
			} else if cs := o.scoutReport.Candidates; len(cs) != 1 || cs[0].Added.Line != 4 || cs[0].Sites[0].At.Line != tt.siteLine {
				t.Errorf("carried candidates = %+v, want added line 4 and existing line %d", cs, tt.siteLine)
			}
		})
	}
}

// Losing the old commit must neither drop a stored finding about surviving
// code nor prevent the issue closing on an unrecoverable legacy judgment.
func TestArchitecturalFollowUpsSurviveMissingJudgedHead(t *testing.T) {
	f := newFiling(t)
	const branch = "kindling/issue-7"
	const kept = "// Keep this resolver"
	f.repo.commit("main", map[string]string{"a.go": "package fixture\n"}, "existing resolver")
	old := f.repo.commit("abandoned", map[string]string{"b.go": "package fixture\n// Removed\n" + kept + "\n"}, "unrebased head")
	ancestor := f.repo.commit(branch, map[string]string{"c.go": "package fixture\n// Observer\n"}, "judged ancestor of merged head")
	head := f.repo.commit(branch, map[string]string{"b.go": "package fixture\n" + kept + "\n"}, "rebased head")
	f.repo.run(f.repo.origin, "branch", "-D", "abandoned")
	f.repo.run(f.repo.origin, "update-ref", "refs/pull/70/head", head)
	f.repo.run(f.repo.origin, "branch", "-D", branch)
	if f.s.ws.hasCommit(context.Background(), old) || f.s.ws.hasCommit(context.Background(), head) {
		t.Fatal("the fixture mirror already has a head")
	}
	legacy := duplicateInstance()
	legacy.Decision = decisionLeave
	removed := duplicateInstance()
	removed.What, removed.Added.Line = "Join the obsolete collector", 2
	in := duplicateInstance()
	recovered := duplicateInstance()
	recovered.Added = Location{Path: "c.go", Line: 2}
	recovered.What = "Share queue observation"
	f.record(
		Attempt{Role: config.RoleArchitecture, Head: old, Started: planStarted, Outcome: outcomeRestructure, Instances: []Instance{legacy}},
		Attempt{
			Role: config.RoleArchitecture, Head: old, Started: planStarted.Add(time.Minute), Outcome: outcomeStructured,
			Instances: []Instance{in, removed}, JudgedLines: []string{kept, "// Removed"},
		},
		Attempt{Role: config.RoleArchitecture, Head: ancestor, Started: planStarted.Add(2 * time.Minute), Outcome: outcomeRestructure, Instances: []Instance{recovered}},
		implemented(head, 1),
	)
	f.edit(func(st *ghState) {
		st.PR = openPR(head, true)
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
			f := newFiling(t)
			head := f.approvedPR(func(dir string) {
				if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package fixture\n\n// Added\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			})
			author := f.ledger()[0]
			in := duplicateInstance()
			in.What = "resolve\x1bthe repository name"
			in.Divergence = "A renamed repository still shows its old name. " + strings.Repeat("@word ", 15000)
			f.record(author, Attempt{Role: config.RoleArchitecture, Head: head, Started: planStarted, Outcome: outcomeStructured, Instances: []Instance{in}})
			f.postDrafts(author.Started, leaseDraft())
			f.edit(func(st *ghState) { st.PR.State, st.PR.Merged = "closed", true })
			if match {
				o, err := f.s.observe(context.Background(), 7)
				if err != nil || len(o.archFollowUps) != 1 {
					t.Fatalf("observe = %v, architecture drafts = %+v", err, o.archFollowUps)
				}
				d := o.archFollowUps[0]
				f.add(github.Issue{Number: 41, Title: d.Title, Body: d.Body})
			}
			f.must()
			f.must()
			wantCreated := 2
			if match {
				wantCreated = 1
				comments := f.commentsOn(41, markerPrefix(kindDraft))
				if len(comments) != 1 || !strings.Contains(comments[0], "a.go:3") || !strings.Contains(comments[0], "b.go:3") {
					t.Fatalf("match comments lack the sites: %q", comments)
				}
			} else {
				for _, issue := range f.created() {
					if issue.Title == "resolve the repository name" {
						if len(issue.Body) > maxCommentBody || !strings.Contains(issue.Body, in.Cost) ||
							!strings.Contains(issue.Body, in.Reason) || !strings.Contains(doneWhen(issue.Body), "b.go:3") {
							t.Errorf("body has %d bytes, want bounded divergence and remaining evidence with sites", len(issue.Body))
						}
					} else if issue.Title != leaseDraft().Title {
						t.Errorf("unexpected title %q", issue.Title)
					}
				}
			}
			assertNoStatements(t, f)
			if len(f.created()) != wantCreated || f.state().Issue.State != "closed" {
				t.Fatalf("created %d issues, issue %s, statements %q", len(f.created()), f.state().Issue.State, f.statements())
			}
		})
	}
}

// Reject recovering a display only when a correctness review runs. An
// approved head may still need the architecture judgment or refusal record.
func TestArchitecturalRecordsRecoverOnApprovedHead(t *testing.T) {
	for _, refused := range []bool{false, true} {
		name := "judgment"
		if refused {
			name = "incomplete"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			head := f.approvedPR(write(t, "kindling/change.go"))
			attempts := f.ledger()
			in := duplicateInstance()
			in.Decision = decisionLeave
			judgment := Attempt{Role: config.RoleArchitecture, Head: head, Started: planStarted, Outcome: outcomeStructured, Instances: []Instance{in}}
			want := "**leave**"
			if refused {
				first := failedRow(config.RoleScout, "result refused again after the repair turn", withHead(head), withStarted(planStarted))
				first.Refused = true
				next := first
				next.Started = first.Started.Add(time.Minute)
				attempts = append(attempts, first, next)
				want = first.Detail
			} else {
				attempts = append(attempts, judgment)
			}
			f.record(attempts...)
			f.edit(func(st *ghState) { st.FailOn = "POST issues/70/comments" })
			if err := f.reconcile(); err == nil {
				t.Fatal("expected the first PR comment write to fail")
			}
			f.must()
			f.must()
			if comments := f.commentsOn(70, markerPrefix(kindArchitecture)); len(comments) != 1 || !strings.Contains(comments[0], want) {
				t.Errorf("architecture comments = %q, want one with %q", comments, want)
			}
			assertNoStatements(t, f)
			if len(f.postedReviews()) != 1 {
				t.Errorf("reviews = %+v, statements = %q", f.postedReviews(), f.statements())
			}
		})
	}
}

// Reject filing all judgments, filing only the final judgment, or filing the
// same draft again when closing the issue takes more than one pass.
func TestArchitecturalFollowUpsAreFiledOnceAtMerge(t *testing.T) {
	f := newFiling(t)
	f.addEpic(40)
	f.edit(func(st *ghState) { st.Parent = 40 })
	const branch = "kindling/issue-7"
	f.repo.commit("main", map[string]string{
		"kindling/owners.go": "package fixture\n// Existing name resolver\n",
		"owners.go":          "package fixture\n// Existing display formatter\n",
	}, "existing sites")
	earlier := f.repo.commit(branch, map[string]string{
		"b.go": "package fixture\n// Removed line\n// Settled line\n// Kept line\n",
	}, "earlier duplicates")
	head := f.repo.commit(branch, map[string]string{
		"b.go": "package fixture\n// Settled line\n\t// Kept line\n// New name resolver\n// New display formatter\n// Leave this line\n",
	}, "replace and add sites")
	// Only the earlier head is in the mirror when the merged PR reaches observe.
	// Fetch it first by putting the earlier head at a separate local ref.
	f.repo.run(f.repo.origin, "branch", "earlier", earlier)
	f.repo.run(f.repo.ws.mirror(), "fetch", "-q", "origin", "earlier")

	instance := func(line int, title, decision, other string) Instance {
		in := duplicateInstance()
		in.Added.Line, in.What, in.Decision = line, title, decision
		in.Existing = []Location{{Path: other, Line: 2}}
		return in
	}
	f.record(
		Attempt{Role: config.RoleArchitecture, Head: earlier, Started: planStarted, Outcome: outcomeRestructure, Instances: []Instance{
			instance(2, "Removed collector merge", decisionConsolidate, "owners.go"),
			instance(3, "Settled queue refresh", decisionConsolidate, "owners.go"),
			instance(4, "Join the lease expiry checks", decisionIssue, "owners.go"),
		}},
		implemented(head, 1),
		Attempt{Role: config.RoleArchitecture, Head: head, Started: planStarted.Add(time.Minute), Outcome: outcomeStructured, Instances: []Instance{
			instance(2, "Keep queue refresh separate", decisionLeave, "owners.go"),
			instance(4, "Reuse the existing name resolver", decisionConsolidate, "kindling/owners.go"),
			instance(5, "Share the display formatting", decisionIssue, "owners.go"),
			instance(6, "Keep the status output separate", decisionLeave, "owners.go"),
		}},
	)
	f.edit(func(st *ghState) {
		st.PR = openPR(head, true)
		st.PR.State, st.PR.Merged, st.PR.Head.Ref = "closed", true, branch
		st.HideParent = 40
	})
	if err := f.reconcile(); err == nil || f.state().Issue.State != "open" || len(f.created()) != 3 {
		t.Fatalf("first filing should create three issues and stop before closing: %v, issues %+v", err, f.created())
	}
	f.edit(func(st *ghState) { st.HideParent = 0 })
	f.must()
	f.must()

	want := map[string][]string{
		"Join the lease expiry checks":     {shortSHA(earlier), "b.go:4", "owners.go:2"},
		"Reuse the existing name resolver": {shortSHA(head), "b.go:4", "kindling/owners.go:2"},
		"Share the display formatting":     {shortSHA(head), "b.go:5", "owners.go:2"},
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
		assertFiledPriority(t, i, option)
		for _, text := range append(evidence, "**Done when:**", "duplicate, present risk", "Divergence", "Cost", "Both callers need the current name.") {
			if !strings.Contains(i.Body, text) {
				t.Errorf("%q lacks %q in its body", i.Title, text)
			}
		}
		origin, err := f.s.originOf(i)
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

// Reject another architectural retry or escalation after the repair limit, and
// an incomplete review that goes unrecorded or publishes again on a retry.
func TestArchitecturalRefusalsProceedToCorrectnessReview(t *testing.T) {
	for _, role := range []string{config.RoleScout, config.RoleArchitecture} {
		t.Run(role, func(t *testing.T) {
			valid := duplicateCandidate()
			valid.Added.Path = "a.go"
			valid.Sites[0].At = Range{Path: "b.txt", Line: 1, Lines: 1}
			invalid := valid
			invalid.Added.Line = 40
			judgment := duplicateInstance()
			judgment.Added = Location{Path: "a.go", Line: 40}
			judgment.Existing = []Location{{Path: "b.txt", Line: 1}}
			bad := mustJSON(scoutResult{Searched: []string{"name"}, Candidates: []Candidate{invalid}})
			h := &scriptedReviewer{}
			var actions []actionKind
			refusedAction := actScout
			if role == config.RoleArchitecture {
				h.results = append(h.results, mustJSON(scoutResult{Searched: []string{"name"}, Candidates: []Candidate{valid}}))
				actions = append(actions, actScout)
				bad = mustJSON(archResult{Status: "judged", Instances: []Instance{judgment}})
				refusedAction = actArchReview
			}
			for range maxHarnessFailures {
				h.results = append(h.results, bad, bad)
				actions = append(actions, refusedAction)
			}
			approval := reviewResultJSON(outcomeApprove)
			h.results = append(h.results, approval, approval)
			f, _ := reviewFixture(t, h, false, "")
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1, Marker: "Deliberate duplication:"}
				c.Roles = map[string]config.RoleSpec{config.RoleScout: {Profiles: []string{"two/c/low"}}}
			})
			ctx := context.Background()
			for _, want := range actions {
				o, err := f.s.observe(ctx, 7)
				if err != nil {
					t.Fatal(err)
				}
				act := derive(o, f.s.config().Limits)
				if act.kind != want {
					t.Fatalf("action = %+v, want %v", act, want)
				}
				if act.kind == actScout {
					err = f.s.scoutJob(ctx, o, act)
				} else {
					err = f.s.archReviewJob(ctx, o, "two/c/low")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if last := f.lastAttempt(role); !last.Refused || !strings.Contains(last.Detail, "after the repair turn") {
				t.Fatalf("attempt = %+v, want result refused after repair", last)
			}
			if act := f.next(); act.kind != actReview {
				t.Fatalf("action = %+v, want correctness review", act)
			}
			for range 2 {
				if err := f.runReview(); err != nil {
					t.Fatal(err)
				}
			}
			comments := f.commentsOn(70, "did not complete")
			if len(comments) != 1 || !strings.Contains(comments[0], role) ||
				!strings.Contains(comments[0], "result refused again after the repair turn") ||
				!strings.Contains(comments[0], "The head goes to the correctness review") {
				t.Errorf("incomplete architecture comments = %q", comments)
			}
			assertNoStatements(t, f)
			assertNotHeld(t, f)
			if len(f.postedReviews()) != 2 {
				t.Errorf("reviews = %+v, statements = %q, labels = %q", f.postedReviews(), f.statements(), f.labels())
			}
		})
	}
}

// Reject dropping the compatibility path for a judgment already in the store.
func TestStoredRestructureStillRendersAndProceeds(t *testing.T) {
	f := newFixture(t)
	head := f.repo.commit("kindling/issue-7", map[string]string{"b.go": "package fixture\n\n// Added\n"}, "first change")
	f.edit(func(st *ghState) {
		st.PR = openPR(head, true)
		st.PR.Head.Ref = "kindling/issue-7"
	})
	f.record(
		implemented(head, 1),
		Attempt{Role: config.RoleArchitecture, Head: head, Outcome: outcomeRestructure, Detail: "Reuse the existing resolver.", Instances: []Instance{duplicateInstance()}},
	)
	stored := f.lastAttempt(config.RoleArchitecture)
	if record := renderArchitecture(stored); stored.Outcome != outcomeRestructure ||
		!strings.Contains(record, "Reuse the existing resolver.") || !strings.Contains(record, "**consolidate**") {
		t.Errorf("stored judgment rendered as %q", record)
	}
	if act := f.next(); act.kind != actReview {
		t.Errorf("action = %+v, want correctness review", act)
	}
}

// Recounting the full change after either a documentation-only fix or a
// clean rebase would scout the original addition again.
func TestObserveArchitectureKeepsScoutedChange(t *testing.T) {
	f := newFixture(t)
	f.configure(func(c *config.Config) { c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1} })
	head := f.repo.commit("kindling/issue-7", map[string]string{"a.go": "package example\n"}, "add code")
	fix := f.repo.commit("kindling/issue-7", map[string]string{"docs/fix.md": "notes\n"}, "fix documentation")
	f.repo.commit("main", map[string]string{"base.txt": "base changed\n"}, "advance default")
	rebased := f.repo.commit("rebased", map[string]string{
		"a.go": "package example\n", "docs/fix.md": "notes\n",
	}, "preserve the change on the new base")
	scout := doneRow(config.RoleScout, withHead(head))
	scout.Trigger = scoutAdded
	f.repo.fetch()
	for _, tt := range []struct {
		head     string
		attempts []Attempt
	}{
		{fix, []Attempt{scout, implemented(fix, 0)}},
		{rebased, []Attempt{scout, rebasedRow(head, rebased)}},
	} {
		o := observed{
			issue: openIssue(), pr: openPR(tt.head, true), ci: ciSuccess,
			ledger: Ledger{Attempts: tt.attempts},
		}
		if err := f.s.observeArchitecture(context.Background(), &o, pullRequestRecords{}); err != nil {
			t.Fatal(err)
		}
		if got := derive(o, testLimits); got.kind != actReview {
			t.Errorf("next action for %s = %s, want review", tt.head, got.kind)
		}
	}
}

// A judgment with no duplication record still settles the search. Code added
// across unscouted heads still accumulates toward the scout floor.
func TestObserveArchitectureAfterDuplicationRecords(t *testing.T) {
	f := newFixture(t)
	const marker = "Deliberate duplication:"
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{Code: []string{"**/*.go"}, Comments: []string{"//"}, MinAdded: 1, Marker: marker}
	})
	const branch = "kindling/issue-7"
	const existing = "package example\n\nfunc repoName() string { return \"repo\" }\n"
	const added = "package example\n\nfunc projectName() string { return \"repo\" }\n"
	const markedAdded = added + "\n// " + marker + " see a.go.\n"
	f.repo.commit("main", map[string]string{"a.go": existing}, "existing code")
	head := f.repo.commit(branch, map[string]string{"b.go": added}, "code to scout")
	oneMark := f.repo.commit(branch, map[string]string{"b.go": markedAdded}, "record added site")
	bothMarks := f.repo.commit(branch, map[string]string{"a.go": existing + "\n// " + marker + " see b.go.\n"}, "record existing site")
	oneLine := f.repo.commit(branch, map[string]string{"b.go": markedAdded + "// package information\nvar alias = projectName // inline comment\n"}, "add one code line")
	twoLines := f.repo.commit(branch, map[string]string{"b.go": markedAdded + "// package information\nvar alias = projectName // inline comment\nvar name = alias\n"}, "add another code line")
	f.repo.fetch()

	in := duplicateInstance()
	in.Decision = decisionLeave
	scout := doneRow(config.RoleScout, withHead(head))
	scout.Trigger = scoutAdded
	scout.Candidates = 1
	for _, tt := range []struct {
		name, head, judgment string
		floor, added         int
		want                 actionKind
	}{
		{"one missing mark proceeds to correctness review", oneMark, outcomeStructured, 1, 0, actReview},
		{"both marks present", bothMarks, outcomeStructured, 1, 0, actReview},
		{"both marks after restructuring judgment", bothMarks, outcomeRestructure, 1, 0, actReview},
		{"one code line", oneLine, outcomeStructured, 1, 1, actScout},
		{"one line below the floor", oneLine, outcomeStructured, 2, 1, actReview},
		{"two lines across heads", twoLines, outcomeStructured, 2, 2, actScout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f.configure(func(c *config.Config) { c.Architecture.MinAdded = tt.floor })
			judged := Attempt{Role: config.RoleArchitecture, Head: head, Outcome: tt.judgment, Instances: []Instance{in}}
			o := observed{
				issue: openIssue(), pr: openPR(tt.head, true), ci: ciSuccess,
				ledger: Ledger{Attempts: []Attempt{scout, judged, implemented(tt.head, 0)}},
			}
			if err := f.s.observeArchitecture(context.Background(), &o, pullRequestRecords{}); err != nil {
				t.Fatal(err)
			}
			if o.addedSince != tt.added {
				t.Fatalf("addedSince = %d, want %d", o.addedSince, tt.added)
			}
			act := derive(o, testLimits)
			if act.kind != tt.want || tt.want == actScout && act.scout.trigger != scoutAdded {
				t.Errorf("next action = %+v, want %s", act, tt.want)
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
			firstDecision, secondDecision := duplicateInstance(), duplicateInstance()
			secondDecision.Added.Line = 4
			secondDecision.Existing[0].Path = "c.go"
			secondDecision.What = second.Does
			search := scoutResult{Searched: []string{"display name"}}
			if tt.found {
				search.Candidates = []Candidate{second}
			}
			decisions := []Instance{firstDecision}
			if tt.found {
				decisions = append(decisions, secondDecision)
			}

			h := &scriptedReviewer{results: []string{
				mustJSON(search),
				mustJSON(archResult{Status: "judged", Summary: "Reuse the existing resolvers.", Instances: decisions}),
			}}
			f := newFixture(t)
			f.fakeDelivery(h)
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1, Marker: "Deliberate duplication:"}
			})
			f.configure(func(c *config.Config) {
				c.Roles = map[string]config.RoleSpec{config.RoleScout: {Profiles: []string{"two/c/low", "two/c/medium"}}}
			})
			f.configure(func(c *config.Config) { c.Models = map[string]config.Model{"two/c": {ID: "review", Family: "review"}} })
			f.repo.commit("main", map[string]string{
				"a.go": "package example\n\nfunc repoName() string { return \"repo\" }\n// Deliberate duplication: see b.go.\n",
				"c.go": "package example\n\nfunc displayName() string { return \"display\" }\n",
			}, "existing resolvers")
			head := f.repo.commit("kindling/issue-7", map[string]string{
				"b.go": "package example\n\nfunc projectName() string { return \"repo\" }\nfunc label() string { return \"display\" }\n// Deliberate duplication: see a.go.\n",
			}, "add similar resolvers")
			f.edit(func(st *ghState) {
				st.PR = openPR(head, true)
				st.PR.Head.Ref = "kindling/issue-7"
			})

			initial := doneRow(config.RoleScout, withHead(head), withStarted(planStarted))
			initial.Trigger = scoutAdded
			initial.Candidates = 1
			prior := reviewRow(config.RoleArchitecture, outcomeMore, head, withStarted(planStarted.Add(time.Minute)), withDetail("Search for display name resolvers."))
			f.record(initial, prior)
			ctx := context.Background()
			if err := f.s.recordScout(ctx, 7, 70, scoutReport{Head: head, Started: initial.Started, Searched: []string{"repo name"}, Candidates: []Candidate{first}}); err != nil {
				t.Fatal(err)
			}

			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			act := derive(o, f.s.config().Limits)
			if act.kind != actScout || act.scout.trigger != scoutMore {
				t.Fatalf("next action = %+v, want scout triggered by %s", act, scoutMore)
			}
			if err := f.s.scoutJob(ctx, o, act); err != nil {
				t.Fatal(err)
			}
			o, err = f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if act := derive(o, f.s.config().Limits); act.kind != actArchReview {
				t.Fatalf("after rerun: next action = %s, want architecture review", act.kind)
			}
			if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
				t.Fatal(err)
			}

			latest := f.document().Ledger.last()
			if latest == nil || latest.Outcome != outcomeStructured || len(latest.Instances) != len(decisions) {
				t.Fatalf("architectural review = %+v, want %d accepted consolidation decisions", latest, len(decisions))
			}
			brief := h.specs[1].Brief
			if !strings.Contains(brief, "Excerpt of a.go:3") {
				t.Error("reviewer's brief is missing the first scout's site")
			}
			if tt.found && !strings.Contains(brief, "Excerpt of c.go:3") {
				t.Error("reviewer's brief is missing the second scout's site")
			}
		})
	}
}

// Reject using the scout's incremental count as PR size, suppressing the
// first run (including on a replacement PR), or letting pending spread
// candidates bypass the size check.
func TestArchitectureRerunSize(t *testing.T) {
	pr := openPR("current", true)
	earlier := &Attempt{Head: "earlier", PR: pr.Number}
	structure := &Review{Findings: []Finding{{Verified: &verifiedFinding{Question: reviewpolicy.QuestionStructure}}}}
	unverified := &Review{Findings: []Finding{{Severity: "structure"}}}
	for _, tt := range []struct {
		name       string
		latest     *Attempt
		review     *Review
		addedSince int
		prLines    int
		rerunLines int
		want       actionKind
	}{
		{"small later head", earlier, nil, 80, 100, 700, actNone},
		{"small later head with spread alone", earlier, nil, 0, 100, 700, actNone},
		{"verified structure finding", earlier, structure, 80, 100, 700, actScout},
		{"unverified structure finding", earlier, unverified, 80, 100, 700, actNone},
		{"at threshold", earlier, nil, 2, 700, 700, actScout},
		{"above threshold with spread alone", earlier, nil, 0, 701, 700, actArchReview},
		{"first head", nil, nil, 2, 0, 700, actScout},
		{"first head of replacement PR", &Attempt{Head: "earlier", PR: pr.Number - 1}, nil, 2, 100, 700, actScout},
		{"size check disabled", earlier, nil, 2, 2, 0, actScout},
		{"judgment on current head", &Attempt{Head: "current", PR: pr.Number}, nil, 0, 100, 700, actArchReview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{
				pr:   pr,
				arch: tt.latest, latestJudged: tt.latest, review: tt.review,
				addedSince: tt.addedSince, minAdded: 1, prLines: tt.prLines, rerunLines: tt.rerunLines,
				spreadHead: spread.Head{Candidates: []spread.Candidate{{ID: "edit"}}},
			}
			if got := architectureStep(o, "current").kind; got != tt.want {
				t.Errorf("architecture step = %s, want %s", got, tt.want)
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
		want    actionKind
	}{
		{"records present", true, actReview},
		{"records missing", false, actReview},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := duplicateInstance()
			in.Decision, in.Revisit = decisionLeave, "A third resolver appears."
			h := &scriptedReviewer{results: []string{
				mustJSON(archResult{Status: "judged", Summary: "The earlier decision still stands.", Instances: []Instance{in}}),
				mustJSON(archResult{Status: "judged", Summary: "No new instance needs a decision.", Instances: []Instance{}}),
			}}
			f := newFixture(t)
			f.fakeDelivery(h)
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1, RerunLines: 6, Marker: marker}
				c.Models = map[string]config.Model{"two/c": {ID: "review", Family: "review"}}
			})
			const branch = "kindling/issue-7"
			f.repo.commit("main", map[string]string{"a.go": pkg + "\n" + existing}, "existing resolver")
			earlier := f.repo.commit(branch, map[string]string{"b.go": pkg + "\n" + added}, "add duplicate resolver")
			files := map[string]string{"c.go": pkg + "\nconst maxResults = 10\n"}
			if tt.records {
				files["a.go"] = pkg + existingRecord + existing
				files["b.go"] = pkg + addedRecord + added
			}
			head := f.repo.commit(branch, files, "revise the change after architectural review")
			f.edit(func(st *ghState) {
				st.PR = openPR(head, true)
				st.PR.Head.Ref = branch
			})

			prior := Attempt{Role: config.RoleArchitecture, Head: earlier, Started: planStarted, PR: 70, Outcome: outcomeRestructure, Instances: []Instance{in}}
			scout := doneRow(config.RoleScout, withHead(head), withStarted(planStarted.Add(time.Minute)))
			scout.Trigger = scoutAdded
			scout.Candidates = 1
			f.record(prior, scout)
			ctx := context.Background()
			report := scoutReport{Head: head, Started: scout.Started, Searched: []string{"repo name"}, Candidates: []Candidate{duplicateCandidate()}}
			if err := f.s.recordScout(ctx, 7, 70, report); err != nil {
				t.Fatal(err)
			}
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if o.prLines < 6 || o.addedSince != 0 {
				t.Fatalf("PR size = %d, added since scout = %d, want at least 6 and 0", o.prLines, o.addedSince)
			}
			if act := derive(o, f.s.config().Limits); act.kind != actArchReview {
				t.Fatalf("next action = %s, want architecture review", act.kind)
			}
			if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
				t.Fatal(err)
			}

			if len(h.specs) != 2 {
				t.Fatalf("reviewer ran %d times, want an initial turn and a repair", len(h.specs))
			}
			spec := h.specs[0]
			if !strings.Contains(spec.Brief, "/launch/changes.patch") {
				t.Error("reviewer's brief is missing /launch/changes.patch")
			}
			patch, err := os.ReadFile(filepath.Join(spec.LaunchHostDir, "changes.patch"))
			if err != nil {
				t.Error(err)
			} else if diff := string(patch); strings.Contains(diff, added) || strings.Contains(diff, "\n+"+addedRecord) != tt.records {
				t.Errorf("changes.patch should show changes since the earlier judgment, got:\n%s", diff)
			}
			if brief := h.specs[1].Brief; !strings.Contains(brief, "omit") {
				t.Errorf("repair does not say to omit the settled entry: %s", brief)
			}
			latest := f.document().Ledger.last()
			if latest == nil || latest.Outcome != outcomeStructured || len(latest.Instances) != 0 {
				t.Fatalf("architectural review = %+v, want an accepted empty judgment", latest)
			}
			act := f.next()
			if act.kind != tt.want {
				t.Fatalf("next action = %s, want %s", act.kind, tt.want)
			}
		})
	}
}

// A replacement PR has its own denominator. Stored structure findings have no
// effect on scout statistics, including on PRs with scout reports.
func TestArchitectureStatsAcrossPullRequests(t *testing.T) {
	finding := displayRecord[Review]{Value: Review{Findings: []Finding{{Severity: "structure"}}}}
	nonempty := displayRecord[scoutReport]{Value: scoutReport{Candidates: []Candidate{duplicateCandidate()}}}
	doc := issueDocument{
		Ledger: Ledger{Attempts: []Attempt{reviewRow(config.RoleArchitecture, outcomeMore, "", withStarted(planStarted))}},
		PullRequests: map[int]pullRequestRecords{
			70: {
				Scouts:        []displayRecord[scoutReport]{nonempty, {}},
				Architectures: []displayRecord[time.Time]{{Value: planStarted}}, Reviews: []displayRecord[Review]{finding},
			},
			71: {Scouts: []displayRecord[scoutReport]{nonempty}, Reviews: []displayRecord[Review]{finding}},
			72: {Reviews: []displayRecord[Review]{finding}},
		},
	}
	want := ArchitectureStats{ScoutRuns: 3, EmptyScoutRuns: 1, ScoutedPRs: 2, More: 1}
	if got := architectureStats(doc); got != want {
		t.Errorf("architecture stats = %+v, want %+v", got, want)
	}
}

// configure edits a copy of the configuration in force and stores it, as a
// reload would.
func (f *fixture) configure(edit func(*config.Config)) {
	next := *f.s.config()
	edit(&next)
	f.s.cfg.Store(&next)
}
