package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

const decisionBranch = "kindling/issue-7"

func decisionDelivery(head string, files map[string]string, sites ...roles.DecisionSite) Attempt {
	a := implemented(head, 0)
	a.Decisions = []roles.DecisionGroup{{Decision: "Extend role registration and dispatch", Sites: sites}}
	account := spread.CaptureAuthorAccount(a.Decisions, func(site roles.DecisionSite) string {
		return strings.Split(files[site.Path], "\n")[site.Line-1]
	})
	a.DecisionAccount = &account
	return a
}

func recordSpreadHead(f *fixture, a Attempt) {
	f.edit(func(st *ghState) { st.PR.Head.SHA = a.Head })
	f.record(append(f.ledger(), a)...)
}

func threeDecisionFiles() []roles.DecisionSite {
	return []roles.DecisionSite{{Path: "a.go", Line: 4}, {Path: "b.go", Line: 4}, {Path: "c.go", Line: 4}}
}

func authorSpreadFixture(t *testing.T, minAdded int) (*fixture, *scriptedReviewer, string, map[string]string) {
	t.Helper()
	h := &scriptedReviewer{}
	f, before, files := spreadFixture(t, h, false, minAdded)
	delete(files, "existing.go")
	files["a.go"] += "var roles = []string{\"newRole\"}\n"
	files["b.go"] += "const dispatchNewRole = 1\n"
	files["c.go"] += "func registerNewRole() {}\n"
	head := f.repo.commit(decisionBranch, files, "extend unlike role lists")
	// The fixture's first delivery was setup for a repeated edit. The work
	// under test starts with the checked author delivery.
	f.record()
	if head == before {
		t.Fatal("fixture did not change the PR")
	}
	recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
	return f, h, head, files
}

func runSpreadJudgment(t *testing.T, f *fixture, h *scriptedReviewer, o observed, answers []roles.SpreadAnswer) {
	t.Helper()
	if act := derive(o, f.s.config().Limits); act.kind != actArchReview {
		t.Fatalf("action = %+v, want architecture judgment", act)
	}
	h.results = append(h.results, mustJSON(archResult{Status: "judged", SpreadAnswers: answers}))
	if err := f.s.archReviewJob(t.Context(), o, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	if last := f.lastAttempt(config.RoleArchitecture); !last.archJudgment() || len(last.SpreadAnswers) != len(answers) {
		t.Fatalf("judgment = %+v", last)
	}
	if len(h.specs) != len(h.results) {
		t.Fatalf("launched %d turns for %d results", len(h.specs), len(h.results))
	}
}

func spreadIssue(c spread.Candidate) roles.SpreadAnswer {
	a := answerSpread(c, "issue")
	a.Correction = &roles.SpreadCorrection{
		Title: "Centralize role registration", Kind: "task", Planning: "plan",
		Change: "Use one role registry while preserving dispatch and validation.", Acceptance: "A new role is registered and dispatched by extending one list.",
	}
	return a
}

// Unlike role additions must trigger a single judgment even with an empty
// scout. Author corrections are published without filing at merge.
func TestAuthorDecisionSpreadWithEmptyScout(t *testing.T) {
	f, h, head, files := authorSpreadFixture(t, 1)
	group := append(threeDecisionFiles(), roles.DecisionSite{Path: "d.go", Line: 3})
	f.record(decisionDelivery(head, files, group...))
	o := spreadObserve(t, f)
	if act := derive(o, f.s.config().Limits); act.kind != actScout {
		t.Fatalf("action = %+v, want scout", act)
	} else {
		h.results = append(h.results, mustJSON(scoutResult{Searched: []string{"role"}}))
		if err := f.s.scoutJob(t.Context(), o, act); err != nil {
			t.Fatal(err)
		}
	}
	o = spreadObserve(t, f)
	if len(o.spreadHead.Candidates) != 1 || o.spreadHead.Candidates[0].Kind != spread.AuthorDecision {
		t.Fatalf("spread = %+v", o.spreadHead)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{spreadIssue(o.spreadHead.Candidates[0])})
	if len(h.specs) != 2 || f.next().kind != actReview {
		t.Fatal("expected one scout and one judgment before correctness")
	}
	last := f.lastAttempt(config.RoleArchitecture)
	if len(last.SpreadDiscarded) != 1 || last.SpreadDiscarded[0].Path != "d.go" ||
		!strings.Contains(h.specs[1].Brief, "Discarded author site") ||
		len(f.commentsOn(70, "Discarded author site")) != 1 {
		t.Fatalf("discarded site was not reported: %+v", last.SpreadDiscarded)
	}
	squashSpreadHead(t, f)
	if len(f.created()) != 0 {
		t.Fatalf("filed unchecked author decision: %+v", f.created())
	}
}

func squashSpreadHead(t *testing.T, f *fixture) {
	t.Helper()
	f.repo.run(f.repo.origin, "merge", "--squash", decisionBranch)
	f.repo.run(f.repo.origin, "commit", "-m", "squash")
	merged := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	f.edit(func(st *ghState) {
		st.PR.State, st.PR.Merged, st.PR.MergeCommitSHA = "closed", true, merged
	})
	f.must()
	f.must()
}

// Five repeated edits and an equally wide author group share the same cap,
// with the author group first on a tie.
func TestMixedDecisionSpreadSharesCap(t *testing.T) {
	h := &scriptedReviewer{}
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
	f.repo.commit("main", before, "base calls")
	f.repo.run(f.repo.origin, "checkout", "-q", "main")
	f.repo.run(f.repo.origin, "branch", "-f", decisionBranch, "main")
	head := f.repo.commit(decisionBranch, after, "extend five calls and role lists")
	recordSpreadHead(f, decisionDelivery(head, after, sites...))
	o := spreadObserve(t, f)
	if len(o.spreadHead.Candidates) != 5 || len(o.spreadHead.Identities) != 6 ||
		o.spreadHead.OmittedCandidates != 1 || o.spreadHead.Candidates[0].Kind != spread.AuthorDecision {
		t.Fatalf("mixed candidates or order = %+v", o.spreadHead)
	}
	var answers []roles.SpreadAnswer
	for _, c := range o.spreadHead.Candidates {
		answers = append(answers, answerSpread(c, "leave"))
	}
	runSpreadJudgment(t, f, h, o, answers)
	if len(h.specs) != 1 || f.next().kind != actReview {
		t.Fatal("mixed evidence did not settle in one judgment")
	}
}

// The author judgment must survive a rebase and an exact rename before a
// delivery without From edits enough lines to obscure the two-endpoint move.
func TestDecisionSpreadCarriesThroughRenameAndDelivery(t *testing.T) {
	f, h, a, files := authorSpreadFixture(t, 100)
	o := spreadObserve(t, f)
	c := o.spreadHead.Candidates[0]
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(c, "leave")})
	f.repo.commit("main", map[string]string{"unrelated.txt": "advance base\n"}, "new base")
	f.repo.run(f.repo.origin, "checkout", "-q", decisionBranch)
	f.repo.run(f.repo.origin, "rebase", "main")
	rebased := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	recordSpreadHead(f, rebasedRow(a, rebased))
	if got := spreadObserve(t, f).spreadHead; len(got.Candidates) != 0 {
		t.Fatalf("unchanged rebase demanded another judgment: %+v", got)
	}
	f.repo.run(f.repo.origin, "mv", "a.go", "renamed.go")
	f.repo.run(f.repo.origin, "commit", "-m", "rename cited file")
	b := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	f.repo.run(f.repo.origin, "checkout", "-q", "main")
	recordSpreadHead(f, rebasedRow(rebased, b))
	if got := spreadObserve(t, f).spreadHead; len(got.Candidates) != 0 || len(got.Discarded) != 0 {
		t.Fatalf("rename lost the decision or its judgment: %+v", got)
	}
	files["renamed.go"] = strings.Replace(files["a.go"], "package fixture\n\nvar a = resolveOld()", "package moved\n\nvar other = fixtureResolver()", 1)
	head := f.repo.commit(decisionBranch, map[string]string{"renamed.go": files["renamed.go"]}, "edit renamed file")
	sites := threeDecisionFiles()
	sites[0].Path = "renamed.go"
	recordSpreadHead(f, decisionDelivery(head, files, sites...))
	got := spreadObserve(t, f).spreadHead
	if len(got.Candidates) != 0 || len(got.Identities) != 1 || got.Identities[0].ID == c.ID {
		t.Fatalf("delivery after rename did not carry judgment: %+v", got)
	}
	git := f.s.ws.literalMirrorGit(t.Context())
	translation, err := spread.ReadTreeTranslation(git, a, head, f.s.config().Architecture.Classify)
	if err != nil || len(spread.MatchHead(o.spreadHead, got, translation)) != 0 {
		t.Fatalf("fixture must defeat endpoint matching: %v", err)
	}
}

// A maintainer push has no delivery row. Rebasing it must still carry the
// earlier judgment and file its surviving correction once at merge.
func TestRepeatedSpreadCarriesThroughUnrecordedPush(t *testing.T) {
	h := &scriptedReviewer{}
	f, _, _ := spreadFixture(t, h, false, 100)
	o := spreadObserve(t, f)
	c := o.spreadHead.Candidates[0]
	a := spreadIssue(c)
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{a})

	pushed := f.repo.commit(decisionBranch, map[string]string{"maintainer.txt": "clarify usage\n"}, "maintainer push")
	f.repo.commit("main", map[string]string{"base.txt": "advance base\n"}, "new base")
	f.repo.run(f.repo.origin, "checkout", "-q", decisionBranch)
	f.repo.run(f.repo.origin, "rebase", "main")
	rebased := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	f.repo.run(f.repo.origin, "checkout", "-q", "main")
	recordSpreadHead(f, rebasedRow(pushed, rebased))
	got := spreadObserve(t, f).spreadHead
	if len(got.Identities) != 1 || got.Identities[0].ID != c.ID {
		t.Fatalf("the repeated edit must still be measured: %+v", got)
	}
	if len(got.Candidates) != 0 {
		t.Errorf("rebasing an unrecorded push reopened its judgment: %+v", got.Candidates)
	}
	squashSpreadHead(t, f)
	if len(f.created()) != 1 || f.document().Filed[70][spreadKey(a, 70)] != f.created()[0].Number {
		t.Fatalf("expected one filing from the original judgment: %+v", f.created())
	}
}

// A nit can invalidate one site and leave an otherwise qualifying decision.
// A clean rebase must carry the nit exclusion with the surviving identity.
func TestDecisionSpreadDoesNotReopenNitOnRebase(t *testing.T) {
	f, h, _, files := authorSpreadFixture(t, 100)
	files["d.go"] += "func documentRole() {}\n"
	a := f.repo.commit(decisionBranch, files, "extend a fourth role list")
	sites := append(threeDecisionFiles(), roles.DecisionSite{Path: "d.go", Line: 4})
	recordSpreadHead(f, decisionDelivery(a, files, sites...))
	o := spreadObserve(t, f)
	c := o.spreadHead.Candidates[0]
	if c.Kind != spread.AuthorDecision || c.FileCount != 4 {
		t.Fatalf("expected a four-file decision before the nit: %+v", c)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(c, "leave")})

	fixed := strings.Replace(files["d.go"], "documentRole()", "documentNewRole()", 1)
	nit := implemented(f.repo.commit(decisionBranch, map[string]string{"d.go": fixed}, "make the role name explicit"), 0)
	nit.From, nit.Nit = a, true
	recordSpreadHead(f, nit)
	got := spreadObserve(t, f).spreadHead
	if len(got.Candidates) != 0 || len(got.Identities) != 1 || got.Identities[0].ID == c.ID || len(got.Discarded) != 1 {
		t.Fatalf("expected a qualifying but excluded decision after the nit: %+v", got)
	}
	nitID := got.Identities[0].ID

	f.repo.commit("main", map[string]string{"base.txt": "advance base\n"}, "new base")
	f.repo.run(f.repo.origin, "checkout", "-q", decisionBranch)
	f.repo.run(f.repo.origin, "rebase", "main")
	rebased := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	f.repo.run(f.repo.origin, "checkout", "-q", "main")
	recordSpreadHead(f, rebasedRow(nit.Head, rebased))
	got = spreadObserve(t, f).spreadHead
	if len(got.Candidates) != 0 || len(got.Identities) != 1 || got.Identities[0].ID != nitID {
		t.Fatalf("rebasing the nit reopened the author decision: %+v", got)
	}
}

// A measured head without the additions retires a judgment. Restoring the
// exact same additions under the same identity needs a fresh judgment.
func TestDecisionSpreadRetiresAcrossAbsentHead(t *testing.T) {
	f, h, _, files := authorSpreadFixture(t, 100)
	o := spreadObserve(t, f)
	c := o.spreadHead.Candidates[0]
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(c, "leave")})
	old := map[string]string{"unrelated.txt": "intermediate change\n"}
	for _, site := range threeDecisionFiles() {
		old[site.Path] = strings.Join(strings.SplitN(files[site.Path], "\n", 4)[:3], "\n") + "\n"
	}
	b := f.repo.commit(decisionBranch, old, "retire role additions")
	recordSpreadHead(f, implemented(b, 0))
	if got := spreadObserve(t, f).spreadHead; len(got.Identities) != 0 {
		t.Fatalf("intermediate head still has the role decision: %+v", got)
	}
	head := f.repo.commit(decisionBranch, files, "restore role additions")
	recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
	o = spreadObserve(t, f)
	if len(o.spreadHead.Candidates) != 1 || o.spreadHead.Candidates[0].ID != c.ID {
		t.Fatalf("restored identity did not demand fresh judgment: %+v", o.spreadHead)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(c, "leave")})
}

// The actual brief rendering shares the JSON budget. Long leading evidence
// must leave enough short sites for either answer beside another candidate.
func TestDecisionSpreadClipsRenderedEvidence(t *testing.T) {
	h := &scriptedReviewer{}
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
			head := f.repo.commit(decisionBranch, files, "cite long role evidence")
			recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
			o := spreadObserve(t, f)
			if len(o.spreadHead.Candidates) != 2 {
				t.Fatalf("long evidence dropped a candidate: %d candidates", len(o.spreadHead.Candidates))
			}
			brief, evidence, err := f.s.spreadBrief(t.Context(), o)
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
			author := o.spreadHead.Candidates[1]
			if author.Kind != spread.AuthorDecision || len(author.Sites) != 3 || author.Sites[0].OmittedAfterBytes == 0 {
				t.Fatal("missing clipped first site or its two short successors")
			}
			other := answerSpread(o.spreadHead.Candidates[0], "leave")
			for _, a := range []roles.SpreadAnswer{answerSpread(author, "leave"), spreadIssue(author)} {
				problems := spread.ValidateAnswers(evidence, []roles.SpreadAnswer{other, a}, func(answer roles.SpreadAnswer) error {
					_, err := spreadDraft(answer, o.spreadHead.Candidates, o.pr.Number)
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
	h := &scriptedReviewer{}
	f, _, callers := spreadFixture(t, h, false, 100)
	delete(callers, "existing.go")
	// The measured diff against main must detect an edited move, in
	// addition to the exact rename between the two PR heads.
	for i := range 8 {
		callers["a.go"] += fmt.Sprintf("var keep%d = %d\n", i, i)
	}
	f.repo.commit("main", map[string]string{"a.go": callers["a.go"]}, "preserve caller context")
	f.repo.run(f.repo.origin, "branch", "-f", decisionBranch, "main")
	for path, text := range callers {
		callers[path] = strings.Replace(text, "resolveOld", "resolveNew", 1)
	}
	oldHead := f.repo.commit(decisionBranch, callers, "change all resolvers")
	recordSpreadHead(f, implemented(oldHead, 0))
	o := spreadObserve(t, f)
	a := spreadIssue(o.spreadHead.Candidates[0])
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{a})
	f.repo.run(f.repo.origin, "checkout", "-q", decisionBranch)
	f.repo.run(f.repo.origin, "mv", "a.go", "renamed.go")
	f.repo.run(f.repo.origin, "commit", "-m", "rename caller")
	head := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	f.repo.run(f.repo.origin, "checkout", "-q", "main")
	recordSpreadHead(f, rebasedRow(oldHead, head))
	if got := spreadObserve(t, f).spreadHead; len(got.Candidates) != 0 {
		t.Fatalf("rename demanded another judgment: %+v", got)
	}
	squashSpreadHead(t, f)
	created := f.created()
	if len(created) != 1 || !strings.Contains(created[0].Body, `"a.go":3`) {
		t.Fatalf("expected one filing with judged evidence: %+v", created)
	}
	key := spreadKey(a, 70)
	if paths := f.document().SpreadPaths[70][key]; !slices.Contains(paths, "a.go") {
		t.Fatalf("judged paths = %v", paths)
	}
}
