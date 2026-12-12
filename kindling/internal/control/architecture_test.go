package control

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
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
		want string
	}{
		{"valid", func(c *Candidate) { c.Designs = []Location{{Path: "docs/design.md", Line: 2}} }, ""},
		{"range beyond file", func(c *Candidate) { c.Sites[0].At.Lines = 4 }, "candidates[0].sites[0].at"},
		{"site edited in part", func(c *Candidate) { c.Sites[0].At.Lines = 3 }, ""},
		{"site wholly added", func(c *Candidate) { c.Sites[0].At.Line = 5 }, "candidates[0].sites[0].at"},
		{"added range edited in part", func(c *Candidate) { c.Added = Range{Path: "b.go", Line: 2, Lines: 3} }, ""},
		{"added range outside change", func(c *Candidate) { c.Added.Line = 4 }, "candidates[0].added"},
		{"site is the added range", func(c *Candidate) {
			c.Added = Range{Path: "a.go", Line: 4, Lines: 2}
			c.Sites[0].At = c.Added
		}, "candidates[0].sites[0].at"},
		{"site beside the added range", func(c *Candidate) {
			c.Added = Range{Path: "a.go", Line: 5, Lines: 1}
			c.Sites[0].At = Range{Path: "a.go", Line: 3, Lines: 2}
		}, ""},
		{"design outside docs", func(c *Candidate) { c.Designs = []Location{{Path: "a.go", Line: 1}} }, "candidates[0].designs[0]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := duplicateCandidate()
			tt.edit(&c)
			got := validateCandidates(lines, added, docs, []Candidate{c})
			if tt.want == "" && len(got) != 0 || tt.want != "" && !strings.Contains(strings.Join(got, "\n"), tt.want) {
				t.Fatalf("refusals = %v, want %q", got, tt.want)
			}
		})
	}
	candidates := slices.Repeat([]Candidate{duplicateCandidate()}, 16)
	if got := validateCandidates(lines, added, docs, candidates); len(got) == 0 {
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

// The record rule depends on both the decision and the relation, per instance.
// A mark covers only its own file, and removed files need no record.
func TestUnmarkedFiles(t *testing.T) {
	duplicateLeave := duplicateInstance()
	duplicateLeave.Decision = decisionLeave
	similarLeave := duplicateInstance()
	similarLeave.Relation, similarLeave.Decision = "similar", decisionLeave
	similarIssue := duplicateInstance()
	similarIssue.Relation, similarIssue.Decision = "similar", decisionIssue
	otherSimilarLeave := similarLeave
	otherSimilarLeave.Added.Path = "d.go"
	otherSimilarLeave.Existing = []Location{{Path: "c.go", Line: 3}}
	withRemovedSite := duplicateLeave
	withRemovedSite.Existing = append(withRemovedSite.Existing, Location{Path: "removed.go", Line: 1})

	for _, tt := range []struct {
		name      string
		instances []Instance
		marks     []Mark
		removed   string
		want      []string
	}{
		{name: "similar leave", instances: []Instance{similarLeave}},
		{name: "duplicate leave", instances: []Instance{duplicateLeave}, want: []string{"a.go", "b.go"}},
		{name: "similar issue", instances: []Instance{similarIssue}, want: []string{"a.go", "b.go"}},
		{
			name:      "mixed leaves",
			instances: []Instance{otherSimilarLeave, duplicateLeave},
			want:      []string{"a.go", "b.go"},
		},
		{
			name:      "one marked site and one removed site",
			instances: []Instance{withRemovedSite, withRemovedSite},
			marks:     []Mark{{Path: "a.go", Line: 2}},
			removed:   "removed.go",
			want:      []string{"b.go"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			missing := unmarkedFiles(tt.instances, tt.marks, func(path string) bool {
				return path != tt.removed
			})
			if !slices.Equal(missing, tt.want) {
				t.Errorf("unmarked = %v, want %v", missing, tt.want)
			}
			if len(tt.want) == 0 {
				if findings := archFindings(tt.instances, missing, "Deliberate duplication:"); len(findings) != 0 {
					t.Errorf("findings = %+v, want none", findings)
				}
			}
		})
	}
}

// This exercises the persisted handoff, so merely returning success from a
// role, bypassing the second role, or overlooking the requested fix all fail.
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
			f.configure(func(c *config.Config) { c.Limits.ArchitectureRounds = 3 })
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
			author := impl(outcomeDone, head, 0)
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
			if o.arch == nil || o.arch.Outcome != outcomeRestructure || act.kind != actImplement || act.fix.arch == nil {
				t.Fatalf("architecture = %+v, next action = %+v, want restructuring", o.arch, act)
			}
			if !slices.ContainsFunc(act.fix.arch.Findings, func(f Finding) bool {
				return f.Path == "b.go" && f.Severity == severityBlocking &&
					(decision == decisionLeave && strings.Contains(f.Body, "Deliberate duplication:") || decision == decisionConsolidate && f.Line == 3)
			}) {
				t.Errorf("findings = %+v, want a blocking finding at the added site", act.fix.arch.Findings)
			}
			if decision != decisionConsolidate {
				return
			}

			// An empty report still hands the comment-only answer to the judge.
			// The inserted comment moves the existing site, so its old line
			// must be refused and its current line accepted on repair.
			fix := f.repo.commit("kindling/issue-7", map[string]string{
				"a.go": "package example\n\n// Resolver documentation.\n" + existing,
				"b.go": "package example\n\n" + added + "// Deliberate duplication: see a.go.\n",
			}, "add a comment instead of consolidating")
			f.edit(func(st *ghState) { st.PR.Head.SHA = fix })
			author.Head = fix
			if err := f.s.appendAttempt(ctx, 7, author); err != nil {
				t.Fatal(err)
			}
			current := duplicateInstance()
			current.Existing[0].Line++
			h.results = append(h.results,
				mustJSON(scoutResult{Searched: []string{"name"}}),
				mustJSON(archResult{Status: "judged", Summary: "The resolvers still overlap.", Instances: []Instance{duplicateInstance()}}),
				mustJSON(archResult{Status: "judged", Summary: "The resolvers still overlap.", Instances: []Instance{current}}),
			)
			o = observe()
			act = derive(o, f.s.config().Limits)
			if act.kind != actScout || act.scout.trigger != scoutConsolidate {
				t.Fatalf("next action = %s with scout input %+v and %d added lines, want consolidation scout", act.kind, act.scout, o.addedSince)
			}
			if err := f.s.scoutJob(ctx, o, act); err != nil {
				t.Fatal(err)
			}
			o = observe()
			if act = derive(o, f.s.config().Limits); act.kind != actArchReview {
				t.Fatalf("next action after empty report = %+v, want architecture review", act)
			}
			if err := f.s.archReviewJob(ctx, o, profile); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 6 || !strings.Contains(h.specs[4].Brief, "a.go:4") ||
				!strings.Contains(h.specs[5].Brief, "instances[0].existing[0]") {
				t.Fatal("expected the current location in the brief and a repair for the stale location")
			}
			o = observe()
			if act = derive(o, f.s.config().Limits); act.kind != actImplement || o.arch == nil || o.arch.Head != fix || o.arch.Outcome != outcomeRestructure {
				t.Fatalf("next action = %+v, judgment = %+v, want restructuring on the new head", act, o.arch)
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

	scout := Attempt{Role: config.RoleScout, Head: head, Started: planStarted, Outcome: outcomeDone, Trigger: scoutAdded, Candidates: 1}
	judged := Attempt{Role: config.RoleArchitecture, Head: head, Started: planStarted.Add(time.Minute), Outcome: outcomeRestructure, Instances: []Instance{duplicateInstance()}}
	answerScout := Attempt{Role: config.RoleScout, Head: fix, Started: planStarted.Add(2 * time.Minute), Outcome: outcomeDone, Trigger: scoutConsolidate}
	rebase := Attempt{Role: roleKindling, Head: rebased, From: fix, Outcome: outcomeRebased}
	report := scoutReport{Head: head, Started: scout.Started, Candidates: []Candidate{duplicateCandidate()}}
	withCandidates := answerScout
	withCandidates.Candidates = 1
	candidate := duplicateCandidate()
	candidate.Added.Line = 4
	answerReport := scoutReport{Head: fix, Started: withCandidates.Started, Candidates: []Candidate{candidate}}
	replacement := Attempt{Role: config.RoleScout, Head: removed, Started: planStarted.Add(2 * time.Minute), Outcome: outcomeDone, Trigger: scoutUnrecorded}
	records := []displayRecord[scoutReport]{{Value: report}}
	for _, tt := range []struct {
		name, head string
		attempts   []Attempt
		records    []displayRecord[scoutReport]
		siteLine   int
		want       actionKind
	}{
		{"CI fix after nonempty scout", fix, []Attempt{scout, impl(outcomeDone, fix, 0)}, records, 3, actArchReview},
		{"rebase after empty consolidation scout", rebased, []Attempt{scout, judged, answerScout, rebase}, nil, 0, actArchReview},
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
	scout := Attempt{Role: config.RoleScout, Head: head, Outcome: outcomeDone, Trigger: scoutAdded}
	f.repo.fetch()
	for _, tt := range []struct {
		head     string
		attempts []Attempt
	}{
		{fix, []Attempt{scout, impl(outcomeDone, fix, 0)}},
		{rebased, []Attempt{scout, {Role: "kindling", Head: rebased, From: head, Outcome: outcomeRebased}}},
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

// A record fix should not rescout code already searched, but it must add
// every mark. Code added across unscouted heads still accumulates.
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
	scout := Attempt{Role: config.RoleScout, Head: head, Outcome: outcomeDone, Trigger: scoutAdded, Candidates: 1}
	for _, tt := range []struct {
		name, head, judgment string
		floor, added         int
		unmarked             []string
		want                 actionKind
	}{
		{"one missing mark", oneMark, outcomeStructured, 1, 0, []string{"a.go"}, actImplement},
		{"both marks present", bothMarks, outcomeStructured, 1, 0, nil, actReview},
		{"both marks after blocking judgment", bothMarks, outcomeRestructure, 1, 0, nil, actReview},
		{"one code line", oneLine, outcomeStructured, 1, 1, nil, actScout},
		{"one line below the floor", oneLine, outcomeStructured, 2, 1, nil, actReview},
		{"two lines across heads", twoLines, outcomeStructured, 2, 2, nil, actScout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f.configure(func(c *config.Config) { c.Architecture.MinAdded = tt.floor })
			judged := Attempt{Role: config.RoleArchitecture, Head: head, Outcome: tt.judgment, Instances: []Instance{in}}
			o := observed{
				issue: openIssue(), pr: openPR(tt.head, true), ci: ciSuccess,
				ledger: Ledger{Attempts: []Attempt{scout, judged, impl(outcomeDone, tt.head, 0)}},
			}
			if err := f.s.observeArchitecture(context.Background(), &o, pullRequestRecords{}); err != nil {
				t.Fatal(err)
			}
			if o.addedSince != tt.added || !slices.Equal(o.unmarked, tt.unmarked) {
				t.Fatalf("addedSince = %d, unmarked = %v, want %d and %v", o.addedSince, o.unmarked, tt.added, tt.unmarked)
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
			f.configure(func(c *config.Config) { c.Limits.ArchitectureRounds = 2 })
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

			initial := Attempt{Role: config.RoleScout, Head: head, Started: planStarted, Outcome: outcomeDone, Trigger: scoutAdded, Candidates: 1}
			prior := Attempt{Role: config.RoleArchitecture, Head: head, Started: planStarted.Add(time.Minute), Outcome: outcomeMore, Detail: "Search for display name resolvers."}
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
			if latest == nil || latest.Outcome != outcomeRestructure || len(latest.Instances) != len(decisions) {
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

// A repeated scout candidate needs no new judgment, but an empty judgment
// still requires the records from the earlier decision.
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
		{"records missing", false, actImplement},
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
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1, Marker: marker}
				c.Limits.ArchitectureRounds = 2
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

			prior := Attempt{Role: config.RoleArchitecture, Head: earlier, Started: planStarted, Outcome: outcomeRestructure, Instances: []Instance{in}}
			scout := Attempt{Role: config.RoleScout, Head: head, Started: planStarted.Add(time.Minute), Outcome: outcomeDone, Trigger: scoutAdded, Candidates: 1}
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
			if !tt.records {
				if act.fix == nil || act.fix.arch == nil {
					t.Fatal("implement action lacks the architectural findings")
				}
				for _, path := range []string{"a.go", "b.go"} {
					if !slices.ContainsFunc(act.fix.arch.Findings, func(f Finding) bool {
						return f.Path == path && f.Severity == severityBlocking && strings.Contains(f.Body, marker)
					}) {
						t.Errorf("missing blocking duplication record finding for %s", path)
					}
				}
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
		Ledger: Ledger{Attempts: []Attempt{{Role: config.RoleArchitecture, Outcome: outcomeMore, Started: planStarted}}},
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
