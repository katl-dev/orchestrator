package control

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

const makeNit = "sed -i '1s/^line/Line/' a.go"

func nitFixture(t *testing.T, h *scriptedReviewer) (*fixture, string) {
	t.Helper()
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Slots = 1
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.s.config().Roles[config.RoleRechecker] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.edit(func(st *ghState) { st.TrackPR = true })
	f.record(doneRow(config.RoleImplementer, withProfile("two/d/low"), withHead(head), withStarted(time.Now()), func(a *Attempt) { a.Session = "author-session" }))
	return f, head
}

func requireNitFiling(t *testing.T, f *fixture, head string, titles ...string) {
	t.Helper()
	f.edit(func(st *ghState) {
		st.PR.Head.SHA, st.PR.State, st.PR.Merged = head, "closed", true
	})
	f.must()
	var got []string
	for _, issue := range f.created() {
		got = append(got, issue.Title)
	}
	slices.Sort(got)
	slices.Sort(titles)
	if !slices.Equal(got, titles) {
		t.Fatalf("filed %q, want %q", got, titles)
	}
}

func requireDroppedNit(t *testing.T, f *fixture, head, why string) {
	t.Helper()
	reviews := f.postedReviews()
	r := reviews[len(reviews)-1]
	if r.Head != head || r.Nits.Status != nitDropped || !strings.Contains(r.Nits.Reason, why) {
		t.Fatalf("review = %+v, want dropped nits on %s with reason %q", r, head, why)
	}
	finding := r.Findings[0]
	location := fmt.Sprintf("`%s:%d`", finding.Path, finding.Line)
	for _, c := range f.state().Comments[70] {
		if strings.Contains(c.Body, "### Dropped nits") &&
			strings.Contains(c.Body, location) && strings.Contains(c.Body, why) &&
			strings.Contains(c.Body, finding.Body) {
			return
		}
	}
	t.Fatalf("the review comment is missing the dropped nit or its reason: %+v", f.state().Comments[70])
}

// Reject merging before nits settle, testing a different head than the one
// pushed, re-reviewing the edit, and replacing the author or review follow-ups
// with the optional implementer's result, or replacing the original author's
// decision account during a cosmetic rewrite.
func TestNitEditCarriesApprovalAndFollowUps(t *testing.T) {
	raw := reviewResultJSON(outcomeApprove, nitAt("a.go", 1), followUpAt("a.go", 2, leaseDraft()))
	unwanted := tableDraft()
	unwanted.Key, unwanted.Title = "unwanted-nit-draft", "An unrelated nit draft"
	h := &scriptedReviewer{
		results: []string{raw, confirmReview(raw), doneResult(t, unwanted)},
		scripts: []string{"", "", makeNit + "\necho 'another line in the same file' >> a.go"},
	}
	f, start := nitFixture(t, h)
	implementer := f.s.config().Roles[config.RoleImplementer]
	implementer.Paths = []string{"**/*.go"}
	f.s.config().Roles[config.RoleImplementer] = implementer
	author := f.lastAttempt(config.RoleImplementer)
	decisions := []roles.DecisionGroup{{
		Decision: "Use the new lease kind",
		Sites: []roles.DecisionSite{
			{Path: "a.go", Line: 1}, {Path: "a.go", Line: 2}, {Path: "a.go", Line: 3},
		},
	}}
	f.seed(func(d *issueDocument) {
		d.addAttemptDrafts(7, author, []draft{tableDraft()})
		d.Ledger.Attempts[len(d.Ledger.Attempts)-1].Decisions = decisions
	})
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	requireNext(t, f, actNits)
	if merged(f.state()) {
		t.Fatal("merged with unsettled nits")
	}
	f.must()
	f.s.jobs.Wait()
	fixed := f.repo.Run(f.repo.Origin, "rev-parse", branchName(7))
	if fixed == start || !strings.HasPrefix(f.repo.Run(f.repo.Origin, "show", fixed+":a.go"), "Line 1\n") {
		t.Fatalf("nit edit was not pushed: %s", fixed)
	}
	if f.repo.Run(f.repo.Origin, "show", "-s", "--format=%P%n%B", fixed) != f.repo.Run(f.repo.Origin, "show", "-s", "--format=%P%n%B", start) {
		t.Fatal("nit edit must amend the last commit and keep its message")
	}
	edit := f.lastAttempt(config.RoleImplementer)
	if !edit.Nit || edit.Head != fixed || edit.From != start || len(h.specs) != 3 ||
		!strings.Contains(h.specs[2].Brief, `"text":"line 1"`) || !strings.Contains(h.specs[2].Brief, `"replace":["Line 1"]`) {
		t.Fatalf("expected one implementer attempt with the nit list, got %+v after %d launches", edit, len(h.specs))
	}
	if got := f.document().Ledger.followUpAttempts(); len(got) != 1 || !got[0].Started.Equal(author.Started) {
		t.Fatalf("follow-up attempts = %+v, want the original author", got)
	}
	if got := f.document().Ledger.authorDecisions(fixed); !reflect.DeepEqual(got, decisions) {
		t.Fatalf("decision account = %+v, want original author's %+v", got, decisions)
	}
	if edit.Decisions == nil || len(edit.Decisions) != 0 {
		t.Fatalf("nit attempt account = %+v, want an empty list", edit.Decisions)
	}
	reviews := f.postedReviews()
	if len(reviews) != 2 || reviews[1].Nits.Status != nitMade || reviews[1].Family != reviews[0].Family || reviews[1].Author != reviews[0].Author {
		t.Fatalf("want the original approval carried to the nit head, got %+v", reviews)
	}
	requireNext(t, f, actMerge)
	f.must()
	if f.mergedHead() != fixed {
		t.Fatalf("merged %s, want nit head %s", f.mergedHead(), fixed)
	}
	requireNitFiling(t, f, fixed, leaseDraft().Title, tableDraft().Title)
}

func (f *fixture) seedPendingNit(head string) {
	f.t.Helper()
	finding := nitAt("a.go", 1)
	finding.Disposition = reviewpolicy.Nit
	f.seedReview(Review{Head: head, Verdict: outcomeApprove, Profile: "two/c/low", Findings: []Finding{finding}, Nits: reviewNits{Status: nitPending}})
}

const (
	editlessNit  = "Capitalize the opening word."
	firstNitEdit = `"edit":[{"at":{"path":"a.go","line":1},"text":"line 1","replace":["Line 1"]}]`
)

// Reject repairing valid Edit lines or changing their text in either brief.
func TestNitFinderPreservesEditLines(t *testing.T) {
	tabbed := "\tLine 1"
	long := "Line 2 " + strings.Repeat("word ", 30) + "end"
	raw := reviewResultJSON(outcomeApprove, nitAt("a.go", 1))
	raw = strings.Replace(raw, `["Line 1"]`, mustJSON([]string{tabbed, long}), 1)
	script := "{ printf '%s\\n' '" + tabbed + "' '" + long + "'; tail -n +2 a.go; } > edited && mv edited a.go"
	h := &scriptedReviewer{
		results: []string{raw, confirmReview(raw), doneResult(t)},
		scripts: []string{"", "", script},
	}
	f, _ := nitFixture(t, h)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	requireNext(t, f, actNits)
	f.must()
	f.s.jobs.Wait()
	if len(h.specs) != 3 || h.specs[1].Resume != "" || h.specs[2].Resume != "" {
		t.Fatalf("want finder, checker and nit attempt without repair, got %d launches", len(h.specs))
	}
	for _, spec := range h.specs[1:] {
		for _, line := range []string{tabbed, long} {
			if !strings.Contains(spec.Brief, mustJSON(line)) {
				t.Errorf("brief missing unchanged replacement %q: %s", line, spec.Brief)
			}
		}
	}
}

// Reject silently clearing a bad edit, dropping the finding, or adding
// cosmetic recovery guidance for a different field.
func TestNitFinderRepairsOptionalEdit(t *testing.T) {
	nit := nitAt("a.go", 1)
	nit.Body = editlessNit
	raw := reviewResultJSON(outcomeApprove, nit)
	editless := strings.Replace(raw, firstNitEdit, `"edit":null`, 1)
	invalidLines := []string{strings.Repeat("x", 4001), "Line\n1"}
	for _, tc := range []struct {
		name, bad, repaired string
		problems            []string
	}{
		{
			name:     "invalid replacement lines",
			bad:      strings.Replace(raw, `["Line 1"]`, mustJSON(invalidLines), 1),
			repaired: editless,
			problems: []string{
				"findings[0].edit[0].replace[0]: expected at most 4000 characters",
				"findings[0].edit[0].replace[1]: control character U+000A is not allowed",
			},
		},
		{
			name:     "misquoted head line",
			bad:      strings.Replace(raw, `"text":"line 1"`, `"text":"misquoted"`, 1),
			repaired: editless,
			problems: []string{"findings[0].edit[0].text: must be the text of line 1 of a.go on the reviewed head"},
		},
		{
			name:     "malformed edit",
			bad:      strings.Replace(raw, firstNitEdit, `"edit":{}`, 1),
			repaired: editless,
			problems: []string{"findings[0].edit: expected an array"},
		},
		{
			name:     "unrelated field",
			bad:      strings.Replace(raw, `"carries":null`, `"carries":"1"`, 1),
			repaired: raw,
			problems: []string{"findings[0].carries: must be null in a first review"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scriptedReviewer{
				results: []string{tc.bad, tc.repaired, confirmReview(tc.repaired), doneResult(t)},
				scripts: []string{"", "", "", makeNit},
			}
			f, _ := nitFixture(t, h)
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 3 || h.specs[1].Resume != "s1" || h.specs[2].Resume != "" {
				t.Fatalf("want finder, one same-session repair and checker, got %d launches", len(h.specs))
			}
			repair := h.specs[1].Brief
			for _, problem := range tc.problems {
				if !strings.Contains(repair, problem) {
					t.Errorf("repair missing %q: %s", problem, repair)
				}
			}
			withoutEdit := tc.repaired == editless
			wantHints := 0
			if withoutEdit {
				wantHints = 1
			}
			if got := strings.Count(repair, "edit: null"); got != wantHints ||
				(withoutEdit && !strings.Contains(repair, "keep the finding and its cosmetic consequence")) {
				t.Errorf("want %d hints to keep the finding with a null edit, got repair: %s", wantHints, repair)
			}
			checker := h.specs[2].Brief
			if !strings.Contains(checker, mustJSON(nit.Body)) || !strings.Contains(checker, `"consequence": "cosmetic"`) ||
				strings.Contains(checker, `"edit": null`) != withoutEdit {
				t.Fatalf("checker did not receive the repaired finding: %s", checker)
			}
			reviews := f.postedReviews()
			if len(reviews) != 1 || reviews[0].Verdict != outcomeApprove || len(reviews[0].Findings) != 1 {
				t.Fatalf("want one approving review with one finding, got %+v", reviews)
			}
			findings := reviews[0].Findings
			if findings[0].Disposition != reviewpolicy.Nit || (len(findings[0].Edits) == 0) != withoutEdit ||
				len(followUpDrafts(findings)) != 0 {
				t.Fatalf("want a nit with no follow-up and edit absence %t, got %+v", withoutEdit, findings)
			}
			requireNext(t, f, actNits)
			f.must()
			f.s.jobs.Wait()
			if len(h.specs) != 4 || !strings.Contains(h.specs[3].Brief, nit.Body) ||
				strings.Contains(h.specs[3].Brief, `"replace":["Line 1"]`) == withoutEdit {
				t.Fatalf("want the repaired finding in one nit attempt, got %d launches", len(h.specs))
			}
		})
	}
}

// Reject accepting a cosmetic finding without edits but leaving it unsettled
// or filing it, including when the checker supplies the cosmetic consequence.
// A nit rewrite must also retain the completed scout and risk judgments.
func TestNitWithoutEditsMergesOnCarriedApproval(t *testing.T) {
	for _, corrected := range []bool{false, true} {
		t.Run(fmt.Sprintf("checker-corrected=%t", corrected), func(t *testing.T) {
			nit := nitAt("a.go", 1)
			nit.Body = editlessNit
			raw := reviewResultJSON(outcomeApprove, nit)
			raw = strings.Replace(raw, firstNitEdit, `"edit":null`, 1)
			check := confirmReview(raw)
			if corrected {
				raw = strings.Replace(raw, `"consequence":"cosmetic"`, `"consequence":"diagnostics"`, 1)
			}
			h := &scriptedReviewer{results: []string{raw, check, doneResult(t)}, scripts: []string{"", "", makeNit}}
			f, start := nitFixture(t, h)
			f.s.config().Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1}
			f.s.config().Roles[config.RoleScout] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			f.s.config().Roles[config.RoleArchitecture] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			f.s.config().Roles[config.RoleRiskJudge] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			scout := doneRow(config.RoleScout, withHead(start), withStarted(time.Now()))
			scout.Trigger = scoutAdded
			f.record(f.lastAttempt(config.RoleImplementer), scout,
				reviewRow(config.RoleArchitecture, outcomeStructured, start),
				reviewRow(config.RoleRiskJudge, outcomeOrdinary, start))
			if err := f.s.storeUpdate(t.Context(), &job{issue: 7}, scouted{pr: 70, report: scoutReport{Head: start, Started: scout.Started}, rec: scout}); err != nil {
				t.Fatal(err)
			}
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			r := f.postedReviews()[0]
			if r.Verdict != outcomeApprove || len(r.Findings) != 1 || r.Findings[0].Disposition != reviewpolicy.Nit ||
				len(r.Findings[0].Edits) != 0 || len(followUpDrafts(r.Findings)) != 0 {
				t.Fatalf("want an approving nit without edits or a draft, got %+v", r)
			}
			requireNext(t, f, actNits)
			f.must()
			f.s.jobs.Wait()
			o, err := f.s.observe(t.Context(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if o.risk.unjudged {
				t.Fatal("the ordinary risk judgment did not carry to the nit head")
			}
			requireNext(t, f, actMerge)
			f.must()
			fixed := f.mergedHead()
			if len(h.specs) != 3 || fixed == "" || fixed == start {
				t.Fatalf("merged %q after %d launches, want the nit edit after one implementer launch", fixed, len(h.specs))
			}
			for _, want := range []string{editlessNit, "a.go:1", start, `- "a.go"`, "follow_ups"} {
				if !strings.Contains(h.specs[2].Brief, want) {
					t.Errorf("nit brief missing %q: %s", want, h.specs[2].Brief)
				}
			}
			requireNitFiling(t, f, fixed)
		})
	}
}

// Reject scouting a nit head when its source needed no scout. A trailing
// comment edit counts as an added code line even after a comment-only PR.
func TestNitEditDoesNotStartFirstScout(t *testing.T) {
	nit := nitAt("a.go", 3)
	nit.Body = "Capitalize the trailing comment."
	raw := reviewResultJSON(outcomeApprove, nit)
	raw = strings.Replace(raw, `"edit":[{"at":{"path":"a.go","line":3},"text":"line 3","replace":["Line 3"]}]`, `"edit":null`, 1)
	h := &scriptedReviewer{
		results: []string{raw, confirmReview(raw), doneResult(t)},
		scripts: []string{"", "", "sed -i 's@// answer@// Answer@' a.go"},
	}
	f, _ := nitFixture(t, h)
	const code = "package answer\n\nvar value = 42 // answer\n"
	f.repo.Commit("main", map[string]string{"a.go": code}, "add answer")
	start := f.repo.Commit("comment-only", map[string]string{"a.go": code + "\n// Another comment.\n"}, "add comment")
	f.repo.Run(f.repo.Origin, "branch", "-f", branchName(7), start)
	f.edit(func(st *ghState) { st.PR.Head.SHA = start })
	f.record(doneRow(config.RoleImplementer, withProfile("two/d/low"), withHead(start)))
	f.s.config().Architecture = config.Architecture{Code: []string{"**/*.go"}, Comments: []string{"//"}, MinAdded: 1}
	f.s.config().Roles[config.RoleScout] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Roles[config.RoleArchitecture] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	requireNext(t, f, actReview)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	requireNext(t, f, actNits)
	f.must()
	f.s.jobs.Wait()
	requireNext(t, f, actMerge)
	f.must()
	fixed := f.mergedHead()
	if len(h.specs) != 3 || fixed == "" || fixed == start {
		t.Fatalf("merged %q after %d launches, want the nit head after one implementer launch", fixed, len(h.specs))
	}
	requireNitFiling(t, f, fixed)
}

// Reject treating the display severity shared by structure findings as a nit.
func TestStructureFindingDoesNotStartNitJob(t *testing.T) {
	raw := strings.Replace(reviewResultJSON(outcomeApprove, blockingAt("a.go", 1, groundRegression, 0)),
		`"question":"defect"`, `"question":"structure"`, 1)
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, head := nitFixture(t, h)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	r := f.postedReviews()[0]
	if len(r.Findings) != 1 || r.Findings[0].Disposition != reviewpolicy.Structure {
		t.Fatalf("want a structure finding, got %+v", r)
	}
	requireNext(t, f, actMerge)
	f.must()
	if f.mergedHead() != head || len(h.specs) != 2 {
		t.Fatalf("merged %s after %d launches, want the reviewed head without a nit job", f.mergedHead(), len(h.specs))
	}
}

// Reject letting an approved PR's file list override the implementer's globs.
// A fix command that writes the same forbidden file must also drop the edit.
func TestNitEditRespectsImplementerPaths(t *testing.T) {
	const forbidden = "echo 'extra' >> README.md"
	for _, fixCommand := range []bool{false, true} {
		t.Run(fmt.Sprintf("fix-command=%t", fixCommand), func(t *testing.T) {
			h := &scriptedReviewer{results: []string{doneResult(t)}, scripts: []string{makeNit}}
			f, _ := nitFixture(t, h)
			head := f.push(func(dir string) {
				if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("Read me.\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			})
			implementer := f.s.config().Roles[config.RoleImplementer]
			implementer.Paths = []string{"**/*.go"}
			f.s.config().Roles[config.RoleImplementer] = implementer
			if fixCommand {
				f.s.config().Commands.Fix = [][]string{{"bash", "-ec", forbidden}}
			} else {
				h.scripts[0] += "\n" + forbidden
			}
			f.seedPendingNit(head)
			requireNext(t, f, actNits)
			f.must()
			f.s.jobs.Wait()
			requireDroppedNit(t, f, head, `"README.md"`)
			if got := f.postedReviews()[0].Nits.Reason; !strings.Contains(got, "configured paths") {
				t.Fatalf("drop reason does not explain the role restriction: %s", got)
			}
			if len(h.specs) != 1 || strings.Contains(h.specs[0].Brief, `- "README.md"`) || !strings.Contains(h.specs[0].Brief, `- "a.go"`) {
				t.Fatalf("expected only a.go in the allowed list of one attempt, got %+v", h.specs)
			}
			requireNext(t, f, actMerge)
			f.must()
			if f.mergedHead() != head {
				t.Fatalf("merged %s, want the approved head %s", f.mergedHead(), head)
			}
			requireNitFiling(t, f, head)
		})
	}
}

// Reject briefing the implementer on forbidden files or reporting their nits
// as made when the allowed edit succeeds.
func TestNitEditReportsUneditableFindings(t *testing.T) {
	for _, tc := range []struct {
		path  string
		bound string
	}{
		{path: "README.md", bound: "the approved change or the implementer's configured paths"},
		{path: "b.go", bound: "the approved change"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			h := &scriptedReviewer{results: []string{doneResult(t)}, scripts: []string{makeNit}}
			f, head := nitFixture(t, h)
			if tc.path == "README.md" {
				head = f.push(func(dir string) {
					if err := os.WriteFile(filepath.Join(dir, tc.path), []byte("Read me.\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				})
				implementer := f.s.config().Roles[config.RoleImplementer]
				implementer.Paths = []string{"**/*.go"}
				f.s.config().Roles[config.RoleImplementer] = implementer
			}
			editable := nitAt("a.go", 1)
			editable.Disposition, editable.Body = reviewpolicy.Nit, "Capitalize the opening word."
			uneditable := nitAt(tc.path, 1)
			uneditable.Disposition, uneditable.Body = reviewpolicy.Nit, "Reword the first line."
			f.seedReview(Review{
				Head: head, Verdict: outcomeApprove, Profile: "two/c/low",
				Findings: []Finding{editable, uneditable},
				Nits:     reviewNits{Status: nitPending},
			})

			requireNext(t, f, actNits)
			f.must()
			f.s.jobs.Wait()
			if len(h.specs) != 1 {
				t.Fatalf("expected one nit attempt, got %d", len(h.specs))
			}
			if brief := h.specs[0].Brief; !strings.Contains(brief, "### a.go:1") || strings.Contains(brief, "### "+tc.path+":") {
				t.Fatalf("brief should contain only the editable nit, got %q", brief)
			}
			fixed := f.repo.Run(f.repo.Origin, "rev-parse", branchName(7))
			if fixed == head {
				t.Fatal("nit edit was not pushed")
			}
			reviews := f.postedReviews()
			if len(reviews) != 2 || reviews[1].Head != fixed || reviews[1].Nits.Status != nitMade {
				t.Fatalf("want approval carried to the nit head, got %+v", reviews)
			}
			var dropped string
			for _, c := range f.state().Comments[70] {
				if strings.Contains(c.Body, "### Dropped nits") {
					dropped = c.Body
					break
				}
			}
			if !strings.Contains(dropped, "- `"+tc.path+":1`") || !strings.Contains(dropped, uneditable.Body) ||
				!strings.Contains(dropped, "outside "+tc.bound+",") ||
				strings.Contains(dropped, "`a.go:1`") || strings.Contains(dropped, editable.Body) {
				t.Fatalf("expected only the uneditable nit and its reason in the carried review, got %q", dropped)
			}
			requireNext(t, f, actMerge)
			f.must()
			if f.mergedHead() != fixed {
				t.Fatalf("merged %s, want nit head %s", f.mergedHead(), fixed)
			}
		})
	}
}

// Reject launching an implementer that has no editable nits and reporting its
// unchanged head as the reason the nits were dropped.
func TestNitEditSkipsWhenNoFindingIsEditable(t *testing.T) {
	h := &scriptedReviewer{}
	f, head := nitFixture(t, h)
	finding := nitAt("b.go", 1)
	finding.Disposition = reviewpolicy.Nit
	f.seedReview(Review{
		Head: head, Verdict: outcomeApprove, Profile: "two/c/low",
		Findings: []Finding{finding},
		Nits:     reviewNits{Status: nitPending},
	})

	requireNext(t, f, actNits)
	f.must()
	f.s.jobs.Wait()
	if len(h.specs) != 0 {
		t.Fatalf("expected no nit attempt, got %d", len(h.specs))
	}
	requireDroppedNit(t, f, head, `["b.go"] are outside the approved change`)
	requireNext(t, f, actMerge)
	f.must()
	if f.mergedHead() != head {
		t.Fatalf("merged %s, want the approved head %s", f.mergedHead(), head)
	}
}

func TestRenderReviewWithAllNitsMade(t *testing.T) {
	finding := nitAt("a.go", 1)
	finding.Disposition = reviewpolicy.Nit
	r := Review{
		Verdict:  outcomeApprove,
		Findings: []Finding{finding},
		Nits:     reviewNits{Status: nitMade},
		Carried:  &carriedReview{},
	}
	if body := renderReview(r); strings.Contains(body, "### Dropped nits") {
		t.Fatalf("all nits were made, got %q", body)
	}
}

// Reject leaving a cut fence open, appending a closer beyond the nit's share,
// or changing a short body whose fence is already balanced.
func TestRenderReviewClosesFenceInCutNit(t *testing.T) {
	r := Review{
		Verdict: outcomeApprove,
		Nits:    reviewNits{Status: nitDropped},
		Carried: &carriedReview{},
	}
	code := strings.Repeat("example()\n", 500)
	addNit := func(path, body string) string {
		nit := nitAt(path, len(r.Findings)+1)
		nit.Body = body
		nit.Disposition = reviewpolicy.Nit
		r.Findings = append(r.Findings, nit)
		return fmt.Sprintf("\n- `%s:%d`\n", nit.Path, nit.Line)
	}
	for range 30 {
		addNit("example.go", "Simplify this example.\n```go\n"+code+"```")
	}
	const closed = "Keep this example.\n```go\nexample()\n```"
	closedLocation := addNit("closed.go", closed)
	const short = "Simplify this short example.\n```go\nexample()"
	shortLocation := addNit("short.go", short)
	const longPrefix = "Simplify this long example.\n"
	longFence := strings.Repeat("`", 300)
	longLocation := addNit("long.go", longPrefix+longFence+"go\n"+code+longFence)
	addNit("last.go", "Simplify the final example.\n```go\n"+code+"```")

	rendered := renderReview(r)
	for _, nit := range r.Findings {
		location := fmt.Sprintf("\n- `%s:%d`\n", nit.Path, nit.Line)
		before, _, found := strings.Cut(rendered, location)
		if !found {
			t.Errorf("missing dropped-nit location %q", location)
			continue
		}
		if _, _, open := field.OpenFence(before); open {
			t.Errorf("dropped-nit location %q is inside a fence", location)
		}
	}
	if _, _, open := field.OpenFence(rendered); open {
		t.Error("rendered review ends inside a fence")
	}
	if len(rendered) > maxCommentBody {
		t.Errorf("rendered review is %d bytes, limit is %d", len(rendered), maxCommentBody)
	}
	if !strings.Contains(rendered, closedLocation+"\n"+closed+"\n"+shortLocation) {
		t.Error("short balanced nit body changed")
	}
	if !strings.Contains(rendered, shortLocation+"\n"+short+"\n```\n"+longLocation) {
		t.Error("short open nit body is missing its closing fence")
	}
	if !strings.Contains(rendered, longLocation+"\n"+longPrefix+"…\n") {
		t.Error("long open fence was retained beyond the nit's share")
	}
}

// Reject spending an author attempt, changing the next author's profile, or
// using an earlier session. The result repair may resume the nit's own session.
func TestNitAttemptUsesNoAuthorAllowance(t *testing.T) {
	h := &scriptedReviewer{results: []string{`{"status":"done"}`, doneResult(t)}, scripts: []string{makeNit}}
	f, head := nitFixture(t, h)
	f.s.config().Limits.Attempts = 2
	author := f.lastAttempt(config.RoleImplementer)
	f.record(author, failedRow(config.RoleImplementer, "", withProfile("two/c/low"), withStarted(time.Now())))
	f.seedPendingNit(head)
	profiles := f.s.config().Roles[config.RoleImplementer].Profiles
	before := f.document().Ledger
	wantSpent := before.spentAttempts(config.RoleImplementer)
	wantProfile, wantResume := chooseAuthor(before, config.RoleImplementer, profiles, f.s.canResume)
	if wantSpent != f.s.config().Limits.Attempts || wantProfile == profiles[0] {
		t.Fatal("fixture must spend the whole allowance and advance the ordinary author profile")
	}
	requireNext(t, f, actNits)
	f.must()
	f.s.jobs.Wait()
	requireNext(t, f, actMerge)
	after := f.document().Ledger
	profile, resume := chooseAuthor(after, config.RoleImplementer, profiles, f.s.canResume)
	if spent := after.spentAttempts(config.RoleImplementer); spent != wantSpent || profile != wantProfile || resume != wantResume {
		t.Fatalf("author spent %d attempts, next profile and session %q and %q, want %d, %q and %q", spent, profile, resume, wantSpent, wantProfile, wantResume)
	}
	edit := f.lastAttempt(config.RoleImplementer)
	if edit.Profile != profiles[0] || len(h.specs) != 2 || h.specs[0].Resume != "" || h.specs[1].Resume != "s1" {
		t.Fatalf("want a fresh first-profile nit attempt with one same-session repair, got %+v after %d launches", edit, len(h.specs))
	}
}

// Reject losing the edit-less nit or the quoted edit in a blocking fix round.
func TestNitFindingsReachBlockingFixRound(t *testing.T) {
	nit := nitAt("a.go", 1)
	nit.Body = editlessNit
	raw := reviewResultJSON(outcomeChanges, nit, nitAt("a.go", 2), blockingAt("a.go", 3, groundRegression, 0))
	raw = strings.Replace(raw, firstNitEdit, `"edit":null`, 1)
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw), doneResult(t)}, scripts: []string{"", "", makeNit}}
	f, _ := nitFixture(t, h)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	requireNext(t, f, actImplement)
	f.must()
	f.s.jobs.Wait()
	if len(h.specs) != 3 {
		t.Fatalf("want reviewer, checker and implementer, got %d launches", len(h.specs))
	}
	for _, want := range []string{"block `a.go:3`", editlessNit, "a.go:1", `"text":"line 2"`, `"replace":["Line 2"]`} {
		if !strings.Contains(h.specs[2].Brief, want) {
			t.Errorf("fix brief missing %q: %s", want, h.specs[2].Brief)
		}
	}
}

// Reject bounding the edit before fix commands, missing added or deleted
// paths, escalating an optional job, or repeating an interrupted nit attempt.
func TestNitEditDropsAndMergesApprovedHead(t *testing.T) {
	need := Need{Kind: needMaintainer, Summary: "Needs judgment", What: "The edit is ambiguous.", Why: "It changes the meaning.", Category: categoryRequirement, Scope: requirementLocal, Do: "Choose the meaning."}
	done := doneResult(t)
	met := templated(t, implementerResult{Status: outcomeMet, Met: metClaim{Account: "This already holds.", Refs: []string{"a.go"}}})
	for _, tc := range []struct {
		name, script, result, reason string
		fix, check                   string
		prior                        Attempt
		wantFirstProfile             bool
	}{
		{name: "stray edit", script: makeNit + "\necho 'extra' >> a.txt", result: done, reason: `outside the approved change: "a.txt"`},
		{name: "new file", script: makeNit + "\ntouch stray.txt", result: done, reason: `outside the approved change: "stray.txt"`},
		{name: "deletion", script: makeNit + "\nrm b.txt", result: done, reason: `outside the approved change: "b.txt"`},
		{name: "rename", script: makeNit + "\nmv b.txt stray.txt", result: done, reason: `outside the approved change: "b.txt", "stray.txt"`},
		{name: "fix command touches another file", script: makeNit, result: done, reason: `outside the approved change: "a.txt"`, fix: "echo 'extra' >> a.txt"},
		{name: "failed checks", script: makeNit, result: done, reason: "checks still failing", check: "grep -q '^line 1$' a.go"},
		{name: "maintainer need", result: templated(t, implementerResult{Status: "stopped", Need: need}), reason: "Needs judgment"},
		{name: "met", result: met, reason: outcomeNotMechanical},
		{name: "harness failure with earlier failure", script: "exit 1", result: done, reason: "failed", prior: failedRow(config.RoleImplementer, ""), wantFirstProfile: true},
		{name: "abandoned", reason: "interrupted", prior: endedRow(config.RoleImplementer, outcomeAbandoned)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scriptedReviewer{}
			if tc.result != "" {
				h.results, h.scripts = []string{tc.result}, []string{tc.script}
			}
			f, head := nitFixture(t, h)
			f.seedPendingNit(head)
			if tc.fix != "" {
				f.s.config().Commands.Fix = [][]string{{"bash", "-ec", tc.fix}}
			}
			if tc.check != "" {
				f.s.config().Commands.Check = []string{"bash", "-ec", tc.check}
			}
			if tc.prior.Outcome != "" {
				f.seed(func(d *issueDocument) {
					prior := tc.prior
					prior.From, prior.Nit, prior.Started = head, prior.Outcome == outcomeAbandoned, time.Now()
					d.Ledger.Attempts = append(d.Ledger.Attempts, prior)
				})
			}
			requireNext(t, f, actNits)
			f.must()
			f.s.jobs.Wait()
			requireDroppedNit(t, f, head, tc.reason)
			requireNext(t, f, actMerge)
			f.must()
			if f.mergedHead() != head || len(h.specs) != len(h.results) {
				t.Fatalf("merged %s after %d launches, want %s after %d", f.mergedHead(), len(h.specs), head, len(h.results))
			}
			if tc.name == "maintainer need" && f.lastAttempt(config.RoleImplementer).Outcome != outcomeNotMechanical {
				t.Fatal("the optional implementer need must end as not mechanical")
			}
			if tc.wantFirstProfile && f.lastAttempt(config.RoleImplementer).Profile != "two/c/low" {
				t.Fatal("the nit attempt must use the first profile")
			}
			requireNitFiling(t, f, head)
		})
	}
}

// Reject editing before a required rebase and treating an older stored
// approving review as having unsettled nits.
func TestNitPhaseRespectsRebaseAndLegacyReviews(t *testing.T) {
	o := lanePR(7)
	if act := step(o, testLimits); act.kind != actRebase {
		t.Fatalf("behind legacy review: %v", act)
	}
	o.review.Nits.Status = nitPending
	if act := step(o, testLimits); act.kind != actRebase {
		t.Fatalf("behind with nits: %v", act)
	}
	o.behind = false
	if act := step(o, testLimits); act.kind != actNits {
		t.Fatalf("up to date with nits: %v", act)
	}
	var legacy Review
	if err := json.Unmarshal([]byte(`{"head":"h","verdict":"approve"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	o.review = &legacy
	if act := step(o, testLimits); act.kind != actMerge {
		t.Fatalf("up-to-date legacy review: %v", act)
	}

	o.ledger.Attempts = []Attempt{doneRow(config.RoleFixer, withFrom("start"), withHead("h"), func(a *Attempt) { a.Nit = true })}
	o.groupFailed = []github.Job{{Name: "merge group"}}
	if act := step(o, testLimits); act.kind != actImplement {
		t.Fatalf("merge-group failure on a nit head: %v", act)
	}
}

// Reject using the ordinary conflict or CI-fix route for a failed nit head
// and recording the restoration as a rewrite back to its own ancestor.
func TestNitCIFailureRestoresApprovedHead(t *testing.T) {
	for _, role := range []string{config.RoleImplementer, config.RoleFixer} {
		t.Run(role, func(t *testing.T) {
			h := &scriptedReviewer{results: []string{doneResult(t)}, scripts: []string{makeNit}}
			f, start := nitFixture(t, h)
			f.seedPendingNit(start)
			f.must()
			f.s.jobs.Wait()
			fixed := f.repo.Run(f.repo.Origin, "rev-parse", branchName(7))
			if fixed == start {
				t.Fatal("fixture never pushed the edit")
			}
			// A prior Kindling release would have recorded this edit as a fixer.
			f.seed(func(d *issueDocument) {
				for i := range d.Ledger.Attempts {
					if d.Ledger.Attempts[i].Nit {
						d.Ledger.Attempts[i].Role = role
					}
				}
			})
			f.edit(func(st *ghState) {
				st.MainSHA = fixed
				st.MainJobs = []github.Job{{Name: "validate", Status: "completed", Conclusion: "failure"}}
				st.Behind, st.PR.Mergeable, st.PR.MergeableState = 1, new(bool), "dirty"
			})
			requireNext(t, f, actRestoreNits)
			if !f.next().free {
				t.Fatal("restoring a nit head waits for a slot it never uses")
			}
			f.must()
			f.s.jobs.Wait()
			requireDroppedNit(t, f, start, "validate")
			if f.repo.Run(f.repo.Origin, "rev-parse", branchName(7)) != start || f.document().Ledger.rewriteOf(start, fixed) {
				t.Fatal("the original head must be restored without a rewrite edge")
			}
			f.edit(func(st *ghState) {
				st.Behind, st.PR.Mergeable, st.PR.MergeableState = 0, nil, ""
			})
			requireNext(t, f, actMerge)
			f.must()
			if f.mergedHead() != start || len(h.specs) != 1 {
				t.Fatalf("merged %s after %d launches, want %s after one", f.mergedHead(), len(h.specs), start)
			}
			requireNitFiling(t, f, start)
		})
	}
}

// Reject losing the approval when the edit's push landed before a restart,
// and retrying nits when observation says the push never reached the branch.
func TestNitPushRecovery(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(fmt.Sprintf("landed=%t", landed), func(t *testing.T) {
			h := &scriptedReviewer{results: []string{doneResult(t)}, scripts: []string{makeNit}}
			f, start := nitFixture(t, h)
			f.seedPendingNit(start)
			hook := filepath.Join(f.repo.Origin, ".git", "hooks", "pre-receive")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.s.perform(f.s.nits, o)(ctx, jobOf(o)); err == nil {
				t.Fatal("expected the push to stop before settlement")
			}
			doc := f.document()
			if doc.Push == nil || doc.Push.Carry == nil {
				t.Fatal("push did not stage its carried review")
			}
			want := start
			if landed {
				if err := os.Remove(hook); err != nil {
					t.Fatal(err)
				}
				want = doc.Ledger.Attempts[doc.Push.Attempt].Head
				if err := f.s.ws.Push(ctx, f.s.ws.Mirror(), branchName(7), start, want); err != nil {
					t.Fatal(err)
				}
			}
			f.reopenStore()
			f.must()
			f.s.jobs.Wait()
			if f.mergedHead() != want || len(h.specs) != 1 || f.document().Push != nil {
				t.Fatalf("merged %s after %d launches, want %s after one and no pending push", f.mergedHead(), len(h.specs), want)
			}
			if !landed {
				requireDroppedNit(t, f, start, "did not land")
			}
		})
	}
}

// Reject rewriting quoted text or losing the null that marks an insertion.
func TestNitBriefKeepsPlainText(t *testing.T) {
	f := nitAt("a.go", 1)
	f.Disposition = reviewpolicy.Nit
	f.Edits = []templateLineEdit{{At: f.Location, Replace: []string{"\t// a < b && b > c"}}}
	list := nitList([]Finding{f})
	if !strings.Contains(list, `"text":null,"replace":["\t// a < b && b > c"]`) {
		t.Fatalf("list = %q", list)
	}
}

// Reject accepting misquoted text or following a symlink to validate it.
func TestNitFinderRepairsBadCitations(t *testing.T) {
	for _, path := range []string{"a.go", "link.txt"} {
		t.Run(path, func(t *testing.T) {
			bad := reviewResultJSON(outcomeApprove, nitAt(path, 1))
			if path == "a.go" {
				bad = strings.Replace(bad, `"text":"line 1"`, `"text":"misquoted"`, 1)
			}
			good := reviewResultJSON(outcomeApprove, nitAt("a.go", 1))
			h := &scriptedReviewer{results: []string{bad, good, confirmReview(good)}}
			f, head := nitFixture(t, h)
			if path == "link.txt" {
				outside := filepath.Join(t.TempDir(), "outside")
				if err := os.WriteFile(outside, []byte("line 1\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				head = f.push(func(dir string) {
					if err := os.Symlink(outside, filepath.Join(dir, path)); err != nil {
						t.Fatal(err)
					}
				})
			}
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			reviews := f.postedReviews()
			if len(h.specs) != 3 || h.specs[1].Resume != "s1" || !strings.Contains(h.specs[1].Brief, "findings[0].edit[0]") ||
				len(reviews) != 1 || reviews[0].Head != head || reviews[0].Nits.Status != nitPending {
				t.Fatalf("want one repair and a pending nit, got %d launches and %+v", len(h.specs), reviews)
			}
		})
	}
}
