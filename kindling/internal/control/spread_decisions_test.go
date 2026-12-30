package control

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

const decisionBranch = "kindling/issue-7"

func decisionDelivery(head string, files map[string]string, sites ...roles.DecisionSite) ledger.Attempt {
	a := decidetest.Implemented(head, 0)
	a.Decisions = []roles.DecisionGroup{{Decision: "Extend role registration and dispatch", Sites: sites}}
	account := spread.CaptureAuthorAccount(a.Decisions, func(site roles.DecisionSite) string {
		return strings.Split(files[site.Path], "\n")[site.Line-1]
	})
	a.DecisionAccount = &account
	return a
}

func recordSpreadHead(f *fixture, a ledger.Attempt) {
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = a.Head })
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

func runSpreadJudgment(t *testing.T, f *fixture, h *scriptedReviewer, o observe.Observation, answers []roles.SpreadAnswer) {
	t.Helper()
	if act := deriveUnder(f.s, o, f.s.config().Limits); act.Kind != decide.ActArchReview {
		t.Fatalf("action = %+v, want architecture judgment", act)
	}
	h.results = append(h.results, mustJSON(archResult{Status: "judged", SpreadAnswers: answers}))
	if err := runArchReview(f.s, t.Context(), jobOf(o), o, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	if last := f.lastAttempt(config.RoleArchitecture); !last.ArchJudgment() || len(last.SpreadAnswers) != len(answers) {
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
// scout. Its supported correction files at merge.
func TestAuthorDecisionSpreadWithEmptyScout(t *testing.T) {
	f, h, head, files := authorSpreadFixture(t, 1)
	group := append(threeDecisionFiles(), roles.DecisionSite{Path: "d.go", Line: 3})
	f.record(decisionDelivery(head, files, group...))
	o := spreadObserve(t, f)
	if act := deriveUnder(f.s, o, f.s.config().Limits); act.Kind != decide.ActScout {
		t.Fatalf("action = %+v, want scout", act)
	} else {
		h.results = append(h.results, mustJSON(scoutResult{Searched: []string{"role"}}))
		if err := f.s.perform(f.s.jobs.Scout.With(*decidetest.ScoutOf(act.Job)), o)(t.Context(), jobOf(o)); err != nil {
			t.Fatal(err)
		}
	}
	o = spreadObserve(t, f)
	if len(o.SpreadHead.Candidates) != 1 || o.SpreadHead.Candidates[0].Kind != spread.AuthorDecision {
		t.Fatalf("spread = %+v", o.SpreadHead)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{spreadIssue(o.SpreadHead.Candidates[0])})
	if len(h.specs) != 2 || f.next().Kind != decide.ActReview {
		t.Fatal("expected one scout and one judgment before correctness")
	}
	last := f.lastAttempt(config.RoleArchitecture)
	if len(last.SpreadDiscarded) != 1 || last.SpreadDiscarded[0].Path != "d.go" ||
		!strings.Contains(h.specs[1].Brief, "Discarded author site") ||
		len(f.commentsOn(70, "Discarded author site")) != 1 {
		t.Fatalf("discarded site was not reported: %+v", last.SpreadDiscarded)
	}
	squashSpreadHead(t, f)
	if len(f.created()) != 1 {
		t.Fatalf("expected one supported correction: %+v", f.created())
	}
}

func squashSpreadHead(t *testing.T, f *fixture) {
	t.Helper()
	squashSpreadTree(t, f, func() {})
	f.must()
	f.must()
}

func squashSpreadTree(t *testing.T, f *fixture, editTree func()) string {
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
	f.repo.Commit("main", before, "base calls")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	f.repo.Run(f.repo.Origin, "branch", "-f", decisionBranch, "main")
	head := f.repo.Commit(decisionBranch, after, "extend five calls and role lists")
	recordSpreadHead(f, decisionDelivery(head, after, sites...))
	o := spreadObserve(t, f)
	if len(o.SpreadHead.Candidates) != 5 || len(o.SpreadHead.Identities) != 6 ||
		o.SpreadHead.OmittedCandidates != 1 || o.SpreadHead.Candidates[0].Kind != spread.AuthorDecision {
		t.Fatalf("mixed candidates or order = %+v", o.SpreadHead)
	}
	var answers []roles.SpreadAnswer
	for _, c := range o.SpreadHead.Candidates {
		answers = append(answers, answerSpread(c, "leave"))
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
	o := spreadObserve(t, f)
	c := o.SpreadHead.Candidates[0]
	answer := spreadIssue(c)
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answer})
	f.repo.Commit("main", map[string]string{"unrelated.txt": "advance base\n"}, "new base")
	f.repo.Run(f.repo.Origin, "checkout", "-q", decisionBranch)
	f.repo.Run(f.repo.Origin, "rebase", "main")
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	recordSpreadHead(f, decidetest.RebasedRow(a, rebased))
	if got := spreadObserve(t, f).SpreadHead; len(got.Candidates) != 0 {
		t.Fatalf("unchanged rebase demanded another judgment: %+v", got)
	}
	f.repo.Run(f.repo.Origin, "mv", "a.go", "renamed.go")
	f.repo.Run(f.repo.Origin, "commit", "-m", "rename cited file")
	b := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	recordSpreadHead(f, decidetest.RebasedRow(rebased, b))
	if got := spreadObserve(t, f).SpreadHead; len(got.Candidates) != 0 || len(got.Discarded) != 0 {
		t.Fatalf("rename lost the decision or its judgment: %+v", got)
	}
	files["renamed.go"] = strings.Replace(files["a.go"], "package fixture\n\nvar a = resolveOld()", "package moved\n\nvar other = fixtureResolver()", 1)
	head := f.repo.Commit(decisionBranch, map[string]string{"renamed.go": files["renamed.go"]}, "edit renamed file")
	sites := threeDecisionFiles()
	sites[0].Path = "renamed.go"
	recordSpreadHead(f, decisionDelivery(head, files, sites...))
	got := spreadObserve(t, f).SpreadHead
	if len(got.Candidates) != 0 || len(got.Identities) != 1 || got.Identities[0].ID == c.ID {
		t.Fatalf("delivery after rename did not carry judgment: %+v", got)
	}
	git := f.s.ws.LiteralMirrorGit(t.Context())
	translation, err := spread.ReadTreeTranslation(git, a, head, f.s.config().Architecture.Classify)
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
			o := spreadObserve(t, f)
			c := o.SpreadHead.Candidates[0]
			answer := spreadIssue(c)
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
				if err := f.reconcile(); err == nil || f.state().Issue.State != "open" {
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
			o := spreadObserve(t, f)
			runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{spreadIssue(o.SpreadHead.Candidates[0])})
			merge := squashSpreadTree(t, f, func() {})
			f.edit(func(st *githubtest.State) {
				st.OmitListMergeSHA = true
				if !available {
					st.PR.MergeCommitSHA = ""
				}
			})
			if !available {
				if err := f.reconcile(); err == nil || !strings.Contains(err.Error(), "has no merge commit SHA") {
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
	o := spreadObserve(t, f)
	answer := spreadIssue(o.SpreadHead.Candidates[0])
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
			o := spreadObserve(t, f)
			c := o.SpreadHead.Candidates[0]
			answer := answerSpread(c, decision)
			if decision == "issue" {
				_, matches, err := f.s.jobs.ArchReview.SpreadBrief(t.Context(), o.Snapshot)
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
	h := &scriptedReviewer{}
	f, _, _ := spreadFixture(t, h, false, 100)
	o := spreadObserve(t, f)
	c := o.SpreadHead.Candidates[0]
	a := spreadIssue(c)
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{a})

	pushed := f.repo.Commit(decisionBranch, map[string]string{"maintainer.txt": "clarify usage\n"}, "maintainer push")
	f.repo.Commit("main", map[string]string{"base.txt": "advance base\n"}, "new base")
	f.repo.Run(f.repo.Origin, "checkout", "-q", decisionBranch)
	f.repo.Run(f.repo.Origin, "rebase", "main")
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	recordSpreadHead(f, decidetest.RebasedRow(pushed, rebased))
	got := spreadObserve(t, f).SpreadHead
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
	h := &scriptedReviewer{}
	f, judged, _ := spreadFixture(t, h, false, 100)
	o := spreadObserve(t, f)
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(o.SpreadHead.Candidates[0], "leave")})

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
	if err := f.s.ws.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if f.s.ws.HasCommit(ctx, missing) || !f.s.ws.HasCommit(ctx, rebased) {
		t.Fatal("fixture mirror must hold only the rebased head of the two recorded heads")
	}
	tokenCalls := 0
	f.repo.Token = func(context.Context) (string, error) {
		tokenCalls++
		return "", fmt.Errorf("unexpected network operation")
	}

	st := f.state()
	o = observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: st.Issue, PR: st.PR, Ledger: f.document().Ledger}}}
	if err := f.s.reader.ReadArchitecture(ctx, &o, issue.PullRequestRecords{}); err != nil {
		t.Fatal(err)
	}
	if tokenCalls != 0 {
		t.Errorf("token calls = %d, want none", tokenCalls)
	}
	if got := o.SpreadHead; len(got.Identities) != 1 || len(got.Candidates) != 0 {
		t.Errorf("spread = %+v, want one identity and no pending candidates", got)
	}
}

func nitExcludedDecision(t *testing.T) (*fixture, map[string]string, ledger.Attempt, string) {
	t.Helper()
	f, h, _, files := authorSpreadFixture(t, 100)
	files["d.go"] += "func documentRole() {}\n"
	a := f.repo.Commit(decisionBranch, files, "extend a fourth role list")
	sites := append(threeDecisionFiles(), roles.DecisionSite{Path: "d.go", Line: 4})
	recordSpreadHead(f, decisionDelivery(a, files, sites...))
	o := spreadObserve(t, f)
	c := o.SpreadHead.Candidates[0]
	if c.Kind != spread.AuthorDecision || c.FileCount != 4 {
		t.Fatalf("expected a four-file decision before the nit: %+v", c)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(c, "leave")})

	fixed := strings.Replace(files["d.go"], "documentRole()", "documentNewRole()", 1)
	nit := decidetest.Implemented(f.repo.Commit(decisionBranch, map[string]string{"d.go": fixed}, "make the role name explicit"), 0)
	nit.From, nit.Nit = a, true
	recordSpreadHead(f, nit)
	got := spreadObserve(t, f).SpreadHead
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
	got := spreadObserve(t, f).SpreadHead
	if len(got.Candidates) != 0 || len(got.Identities) != 1 || got.Identities[0].ID != nitID {
		t.Fatalf("rebasing the nit reopened the author decision: %+v", got)
	}
}

func recordNitRestore(f *fixture, nit ledger.Attempt) {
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
	o := spreadObserve(t, f)
	var repeatID, decisionID string
	var answers []roles.SpreadAnswer
	for _, c := range o.SpreadHead.Candidates {
		switch c.Kind {
		case spread.RepeatedEdit:
			repeatID = c.ID
		case spread.AuthorDecision:
			decisionID = c.ID
		}
		answers = append(answers, answerSpread(c, "leave"))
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
	if got := spreadObserve(t, f).SpreadHead; len(got.Identities) != 0 {
		t.Fatalf("nit still has a qualifying identity: %+v", got)
	}
	recordNitRestore(f, nit)

	pushed := f.repo.Commit(decisionBranch, map[string]string{"maintainer.txt": "clarify usage\n"}, "maintainer push")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = pushed })
	got := spreadObserve(t, f).SpreadHead
	if len(got.Identities) != 1 || got.Identities[0].ID != repeatID || len(got.Candidates) != 0 {
		t.Errorf("maintainer push reopened the repeated edit: %+v", got)
	}

	// Take the delivery route from the same restored head and ledger.
	f.repo.Run(f.repo.Origin, "branch", "-f", decisionBranch, a)
	c := f.repo.Commit(decisionBranch, map[string]string{"unrelated.txt": "later delivery\n"}, "update a note")
	recordSpreadHead(f, decisionDelivery(c, files, threeDecisionFiles()...))
	got = spreadObserve(t, f).SpreadHead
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
	got := spreadObserve(t, f).SpreadHead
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
			h := &scriptedReviewer{}
			f, _, old := spreadFixture(t, h, false, 100)
			o := spreadObserve(t, f)
			a := f.repo.Commit(decisionBranch, map[string]string{"maintainer.txt": "clarify usage\n"}, "maintainer push")
			if judgeApproved {
				f.edit(func(st *githubtest.State) { st.PR.Head.SHA = a })
				o = spreadObserve(t, f)
			}
			if len(o.SpreadHead.Candidates) != 1 || o.SpreadHead.Candidates[0].Kind != spread.RepeatedEdit {
				t.Fatalf("expected one repeated edit before the nit: %+v", o.SpreadHead)
			}
			candidate := o.SpreadHead.Candidates[0]
			runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(candidate, "leave")})

			nit := decidetest.Implemented(f.repo.Commit(decisionBranch, map[string]string{"a.go": old["a.go"]}, "keep the original caller"), 0)
			nit.From, nit.Nit = a, true
			recordSpreadHead(f, nit)
			if got := spreadObserve(t, f).SpreadHead; len(got.Identities) != 0 {
				t.Fatalf("nit still has a repeated edit: %+v", got)
			}
			recordNitRestore(f, nit)

			c := f.repo.Commit(decisionBranch, map[string]string{"unrelated.txt": "later delivery\n"}, "update a note")
			recordSpreadHead(f, decidetest.Implemented(c, 0))
			got := spreadObserve(t, f).SpreadHead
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
	o := spreadObserve(t, f)
	c := o.SpreadHead.Candidates[0]
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(c, "leave")})
	old := map[string]string{"unrelated.txt": "intermediate change\n"}
	for _, site := range threeDecisionFiles() {
		old[site.Path] = strings.Join(strings.SplitN(files[site.Path], "\n", 4)[:3], "\n") + "\n"
	}
	b := f.repo.Commit(decisionBranch, old, "retire role additions")
	recordSpreadHead(f, decidetest.Implemented(b, 0))
	if got := spreadObserve(t, f).SpreadHead; len(got.Identities) != 0 {
		t.Fatalf("intermediate head still has the role decision: %+v", got)
	}
	head := f.repo.Commit(decisionBranch, files, "restore role additions")
	recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
	o = spreadObserve(t, f)
	if len(o.SpreadHead.Candidates) != 1 || o.SpreadHead.Candidates[0].ID != c.ID {
		t.Fatalf("restored identity did not demand fresh judgment: %+v", o.SpreadHead)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answerSpread(c, "leave")})
}

// Reject clipping during measurement or rendering, sharing spare space only
// with later candidates, and reserving full match excerpts ahead of sites.
// Also reject displayed site labels that diverge from validated citations.
func TestSpreadBriefKeepsWholeCandidatesWithinSharedBudget(t *testing.T) {
	for _, withMatches := range []bool{false, true} {
		t.Run(fmt.Sprintf("matches=%t", withMatches), func(t *testing.T) {
			f, _, old := spreadFixture(t, &scriptedReviewer{}, false, 100)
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
			o := spreadObserve(t, f)
			candidates := o.SpreadHead.Candidates
			if len(candidates) != 2 || candidates[0].Kind != spread.RepeatedEdit || candidates[1].Kind != spread.AuthorDecision {
				t.Fatalf("expected a wide repeated edit followed by an author decision, got %d candidates", len(candidates))
			}
			brief, evidence, err := f.s.jobs.ArchReview.SpreadBrief(t.Context(), o.Snapshot)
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
	h := &scriptedReviewer{}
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
	o := spreadObserve(t, f)
	candidates := o.SpreadHead.Candidates
	if len(candidates) != 2 || len(candidates[0].Paths) != wideFiles || len(strings.Join(candidates[0].Paths, ", ")) <= field.ProseCap {
		t.Fatal("expected two candidates and a measured path list larger than the draft body cap")
	}
	wide := candidates[0]
	answer := spreadIssue(wide)
	d, err := consolidation.SpreadDraft(answer, candidates, o.PR.Number)
	if err != nil {
		t.Fatal(err)
	}
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{answer, answerSpread(candidates[1], "leave")})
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
			head := f.repo.Commit(decisionBranch, files, "cite long role evidence")
			recordSpreadHead(f, decisionDelivery(head, files, threeDecisionFiles()...))
			o := spreadObserve(t, f)
			if len(o.SpreadHead.Candidates) != 2 {
				t.Fatalf("long evidence dropped a candidate: %d candidates", len(o.SpreadHead.Candidates))
			}
			brief, evidence, err := f.s.jobs.ArchReview.SpreadBrief(t.Context(), o.Snapshot)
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
			other := answerSpread(o.SpreadHead.Candidates[0], "leave")
			for _, a := range []roles.SpreadAnswer{answerSpread(author, "leave"), spreadIssue(author)} {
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
	h := &scriptedReviewer{}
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
	o := spreadObserve(t, f)
	a := spreadIssue(o.SpreadHead.Candidates[0])
	runSpreadJudgment(t, f, h, o, []roles.SpreadAnswer{a})
	f.repo.Run(f.repo.Origin, "checkout", "-q", decisionBranch)
	f.repo.Run(f.repo.Origin, "mv", "a.go", "renamed.go")
	f.repo.Run(f.repo.Origin, "commit", "-m", "rename caller")
	head := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
	recordSpreadHead(f, decidetest.RebasedRow(oldHead, head))
	if got := spreadObserve(t, f).SpreadHead; len(got.Candidates) != 0 {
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
