package control

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func spreadFixture(t *testing.T, h *scriptedReviewer, tests bool, minAdded int) (*fixture, string, map[string]string) {
	t.Helper()
	f := newFiling(t)
	f.fakeDelivery(h)
	f.configure(func(c *config.Config) {
		c.Architecture = config.Architecture{
			Code: []string{"**/*.go"}, Tests: []string{"**/*_test.go"},
			MinAdded: minAdded, Marker: "Deliberate duplication:",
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
	f.repo.commit("main", old, "old callers")
	const branch = "kindling/issue-7"
	head := f.repo.commit(branch, changed, "rename callers")
	f.edit(func(st *ghState) {
		st.PR = openPR(head, true)
		st.PR.Head.Ref = branch
		st.PR.Base.Ref = "main"
	})
	f.record(implemented(head, 0))
	return f, head, old
}

func spreadObserve(t *testing.T, f *fixture) observed {
	t.Helper()
	o, err := f.s.observe(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func answerSpread(c spread.Candidate, decision string) roles.SpreadAnswer {
	return roles.SpreadAnswer{
		Candidates: []roles.SpreadCitation{{Candidate: c.ID, Evidence: []string{"1", "2"}}},
		Decision:   decision, Reason: "The callers all share the same resolver choice.",
		Obligation: "Resolve the repository name", NextEdit: "Change which resolver all callers use.",
		Cost: "One shared resolver removes edits to every caller.",
	}
}

// Reject gating spread on scout output or code-only paths, and using separate
// reviewer calls for the two kinds of evidence.
func TestSpreadJudgmentWithScout(t *testing.T) {
	for _, name := range []string{"empty scout", "test only", "mixed"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := &scriptedReviewer{}
			minAdded := 1
			if name == "test only" {
				minAdded = 100
			}
			f, head, _ := spreadFixture(t, h, name == "test only", minAdded)
			o := spreadObserve(t, f)
			if len(o.spreadHead.Candidates) != 1 {
				t.Fatalf("repeated edits = %+v", o.spreadHead)
			}
			c := o.spreadHead.Candidates[0]
			var instances []Instance
			if name != "test only" {
				report := scoutResult{Searched: []string{"resolver"}}
				if name == "mixed" {
					candidate := duplicateCandidate()
					candidate.Sites[0].At.Path = "existing.go"
					report.Candidates = []Candidate{candidate}
					instance := duplicateInstance()
					instance.Existing[0].Path = "existing.go"
					instances = []Instance{instance}
				}
				h.results = append(h.results, mustJSON(report))
				act := derive(o, f.s.config().Limits)
				if act.kind != actScout {
					t.Fatalf("first action = %+v", act)
				}
				if err := f.s.scoutJob(ctx, o, act); err != nil {
					t.Fatal(err)
				}
				o = spreadObserve(t, f)
			}
			answer := answerSpread(c, "leave")
			answer.Reason = "This is a one-time rename."
			h.results = append(h.results, mustJSON(archResult{Status: "judged", Instances: instances, SpreadAnswers: []roles.SpreadAnswer{answer}}))
			if act := derive(o, f.s.config().Limits); act.kind != actArchReview {
				t.Fatalf("action = %+v, want architectural judgment", act)
			}
			if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
				t.Fatal(err)
			}
			last := f.lastAttempt(config.RoleArchitecture)
			if !last.archJudgment() || len(last.SpreadAnswers) != 1 || len(last.Instances) != len(instances) {
				t.Fatalf("judgment = %+v", last)
			}
			if !strings.Contains(h.specs[len(h.specs)-1].Brief, c.ID) || len(h.specs) != len(h.results) {
				t.Fatalf("expected one joint judgment with evidence, got %d runs", len(h.specs))
			}
			if act := f.next(); act.kind != actReview {
				t.Fatalf("unchanged head action = %+v", act)
			}
			f.repo.commit("main", map[string]string{"unrelated.txt": "new base\n"}, "advance base")
			f.repo.run(f.repo.origin, "checkout", "-q", "kindling/issue-7")
			f.repo.run(f.repo.origin, "rebase", "main")
			rebased := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
			f.repo.run(f.repo.origin, "checkout", "-q", "main")
			f.edit(func(st *ghState) { st.PR.Head.SHA = rebased })
			f.record(append(f.ledger(), rebasedRow(head, rebased))...)
			o = spreadObserve(t, f)
			if len(o.spreadHead.Candidates) != 0 || derive(o, f.s.config().Limits).kind != actReview {
				t.Fatalf("unchanged rebase repeats review: %+v", o.spreadHead)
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
	h := &scriptedReviewer{}
	f, _, _ := spreadFixture(t, h, true, 100)
	o := spreadObserve(t, f)
	c := o.spreadHead.Candidates[0]
	a := answerSpread(c, "consolidate")
	a.Candidates[0].Evidence = []string{"unknown"}
	h.results = []string{
		mustJSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{a}}),
		mustJSON(archResult{Status: "judged"}),
	}
	if err := f.s.archReviewJob(context.Background(), o, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || h.specs[1].Resume != "s1" ||
		!strings.Contains(h.specs[1].Brief, "unknown") || !strings.Contains(h.specs[1].Brief, "leave or issue") {
		t.Fatalf("repair did not explain invalid citations and decision: %+v", h.specs)
	}
	if last := f.lastAttempt(config.RoleArchitecture); !last.Refused {
		t.Fatalf("accepted missing spread answer: %+v", last)
	}
	if act := f.next(); act.kind != actReview {
		t.Fatalf("refused judgment blocked correctness: %+v", act)
	}
}

// A failed mixed judgment spends the spread candidate's turn, but must leave
// the scout report available for the duplicate review's existing retries.
func TestSpreadFailurePreservesScoutRetries(t *testing.T) {
	for _, name := range []string{"refused then judged", "refusal limit", outcomeTimeout, outcomeAbandoned, "timeout then refused"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := &scriptedReviewer{}
			f, head, _ := spreadFixture(t, h, false, 1)
			o := spreadObserve(t, f)
			candidate := duplicateCandidate()
			candidate.Sites[0].At.Path = "existing.go"
			h.results = []string{mustJSON(scoutResult{Searched: []string{"resolver"}, Candidates: []Candidate{candidate}})}
			act := derive(o, f.s.config().Limits)
			if act.kind != actScout {
				t.Fatalf("first action = %+v", act)
			}
			if err := f.s.scoutJob(ctx, o, act); err != nil {
				t.Fatal(err)
			}
			o = spreadObserve(t, f)
			if len(o.spreadHead.Candidates) != 1 || o.scoutReport == nil || len(o.scoutReport.Candidates) != 1 {
				t.Fatalf("expected both kinds of candidate, got %+v and %+v", o.spreadHead, o.scoutReport)
			}
			instance := duplicateInstance()
			instance.Existing[0].Path = "existing.go"
			judgment := mustJSON(archResult{Status: "judged", Instances: []Instance{instance}})
			if name == outcomeTimeout || name == outcomeAbandoned || name == "timeout then refused" {
				// Recover the failed combined attempt from the ledger, as
				// observation does after a timeout or interrupted launch.
				outcome := outcomeTimeout
				if name == outcomeAbandoned {
					outcome = outcomeAbandoned
				}
				f.record(append(f.ledger(), Attempt{
					Role: config.RoleArchitecture, Head: head, PR: 70, PlanStarted: o.planScope(),
					Outcome: outcome, Candidates: 1, SpreadCandidates: o.spreadHead.Candidates,
				})...)
			} else {
				// A valid duplicate decision without the spread answer
				// cannot pass either the initial judgment or its repair.
				h.results = append(h.results, judgment, judgment)
				if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
					t.Fatal(err)
				}
				if last := f.lastAttempt(config.RoleArchitecture); !last.Refused || last.Candidates != 1 {
					t.Fatalf("combined judgment was not refused: %+v", last)
				}
			}
			o = spreadObserve(t, f)
			if act := derive(o, f.s.config().Limits); act.kind != actArchReview {
				t.Fatalf("failed combined judgment lost duplicate retry: %+v", act)
			}
			if len(o.spreadHead.Candidates) != 0 || o.scoutReport == nil || len(o.scoutReport.Candidates) != 1 {
				t.Fatalf("retry evidence = %+v and %+v", o.spreadHead, o.scoutReport)
			}
			refuseRetry := name == "refusal limit" || name == "timeout then refused"
			if refuseRetry {
				instance.Added.Line = 99
				bad := mustJSON(archResult{Status: "judged", Instances: []Instance{instance}})
				h.results = append(h.results, bad, bad)
			} else {
				h.results = append(h.results, judgment)
			}
			if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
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
			} else if !last.archJudgment() || len(last.Instances) != 1 {
				t.Fatalf("duplicate retry did not record its judgment: %+v", last)
			}
			want := actReview
			if name == "timeout then refused" {
				want = actEscalate
			}
			if act := f.next(); act.kind != want {
				t.Fatalf("duplicate review did not settle at its usual limit: %+v", act)
			}
		})
	}
}

// Reject a failed review comment and refusal streak that disagree about mixed
// attempts, or a duplicate-only failure counted as a spread-only refusal.
func TestMixedArchReviewAgreement(t *testing.T) {
	for _, tt := range []struct {
		name             string
		spreadCandidates []spread.Candidate
		candidates       int
		onlyArchRefusals bool
	}{
		{"spread-only", []spread.Candidate{{ID: "repeated"}}, 0, true},
		{"mixed", []spread.Candidate{{ID: "repeated"}}, 1, false},
		{"duplicate-only", nil, 1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := Attempt{
				Role: config.RoleArchitecture, Outcome: outcomeTimeout,
				Candidates: tt.candidates, SpreadCandidates: tt.spreadCandidates,
			}
			l := Ledger{Attempts: []Attempt{a}}
			n, onlyArchRefusals := l.trailingHarnessFailures()
			if n != 1 || onlyArchRefusals != tt.onlyArchRefusals {
				t.Errorf("trailingHarnessFailures() = (%d, %t), want (1, %t)", n, onlyArchRefusals, tt.onlyArchRefusals)
			}
			if len(a.SpreadCandidates) > 0 {
				comment := renderArchitecture(a)
				retainsPolicy := strings.Contains(comment, "retain their normal review policy")
				if retainsPolicy != !tt.onlyArchRefusals || retainsPolicy == onlyArchRefusals {
					t.Errorf("comment %q disagrees with expected refusal streak %t or actual streak %t", comment, tt.onlyArchRefusals, onlyArchRefusals)
				}
			}
		})
	}
}

// Reject filing judgments eagerly, filing a removed edit, losing the standing
// issue on an intake match, or filing a second issue after a repeated merge.
func TestSpreadFilesAtMerge(t *testing.T) {
	for _, name := range []string{"survives", "removed", "covered", "intake", "duplicate", "cap"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := &scriptedReviewer{}
			f, head, old := spreadFixture(t, h, false, 100)
			if name == "covered" {
				f.add(github.Issue{Number: 91, Title: "Repeated edit Old New", Body: "a.go b.go c.go d.go\n\n**Done when:** Resolve the repository name."})
			}
			o := spreadObserve(t, f)
			c := o.spreadHead.Candidates[0]
			a := answerSpread(c, "issue")
			a.Correction = &roles.SpreadCorrection{
				Title: "Resolve the repository name", Kind: "task",
				Change:     "One implementation serves the sites at b.go:3 and existing.go:3.",
				Acceptance: "One implementation serves the sites at b.go:3 and existing.go:3.", Planning: "plan",
			}
			var instances []Instance
			if name == "covered" {
				_, matches, err := f.s.spreadBrief(ctx, o)
				if err != nil || !matches[0].Matches[91] {
					t.Fatalf("missing offered match: %v, %v", matches, err)
				}
				number := 91
				a.CoveredBy, a.Correction = &number, nil
			}
			if name == "intake" {
				d, err := spreadDraft(a, o.spreadHead.Candidates, 70)
				if err != nil {
					t.Fatal(err)
				}
				f.add(github.Issue{Number: 91, Title: d.Title, Body: d.Body})
			}
			if name == "duplicate" {
				in := duplicateInstance()
				in.Existing[0].Path = "existing.go"
				instances = []Instance{in}
				// A scout supplies the existing site for the joint judgment.
				candidate := duplicateCandidate()
				candidate.Sites[0].At.Path = "existing.go"
				o.scoutReport = &scoutReport{Candidates: []Candidate{candidate}}
			}
			h.results = []string{mustJSON(archResult{Status: "judged", Instances: instances, SpreadAnswers: []roles.SpreadAnswer{a}})}
			if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
				t.Fatal(err)
			}
			if last := f.lastAttempt(config.RoleArchitecture); !last.archJudgment() {
				t.Fatalf("invalid judgment: %+v", last)
			}
			if len(f.created()) != 0 {
				t.Fatal("filed correction before merge")
			}
			if name == "removed" {
				delete(old, "existing.go")
				head = f.repo.commit("kindling/issue-7", old, "remove repeated edit")
			}
			// Squash onto main so merge selection can read the actual merged change.
			f.repo.run(f.repo.origin, "merge", "--squash", "kindling/issue-7")
			if name == "removed" {
				// A squash without a remaining diff cannot commit; keep an unrelated change.
				f.repo.commit("main", map[string]string{"unrelated.txt": "remaining change\n"}, "squash")
			} else {
				f.repo.run(f.repo.origin, "commit", "-m", "squash")
			}
			merged := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
			f.edit(func(st *ghState) {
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
			key := spreadKey(a, 70)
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
	h := &scriptedReviewer{}
	f, head, _ := spreadFixture(t, h, false, 100)
	f.configure(func(c *config.Config) { c.Spread.RepeatFiles = 5 })
	if o := spreadObserve(t, f); len(o.spreadHead.Candidates) != 0 || derive(o, f.s.config().Limits).kind != actReview {
		t.Fatalf("below-floor change reached architectural review: %+v", o.spreadHead)
	}
	f.configure(func(c *config.Config) { c.Spread.RepeatFiles = 4 })
	f.repo.run(f.repo.origin, "branch", "stack-parent", head)
	child := f.repo.commit("kindling/issue-7", map[string]string{"unrelated.txt": "child change\n"}, "child")
	f.edit(func(st *ghState) {
		st.PR.Head.SHA = child
		st.PR.Base.Ref = "stack-parent"
	})
	f.record(implemented(child, 0))
	if o := spreadObserve(t, f); len(o.spreadHead.Candidates) != 0 || derive(o, f.s.config().Limits).kind != actReview {
		t.Fatalf("stack parent's edits reached child's architectural review: %+v", o.spreadHead)
	}
}

// The implementer can supply a lead on unlike additions even with no scout
// candidates. A rewrite must retain the judgment, and squash must check the
// actual additions before filing and retaining the comparison cohort.
func TestAuthorDecisionJudgmentAndMerge(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprint("removed=", remove), func(t *testing.T) {
			ctx := context.Background()
			h := &scriptedReviewer{}
			f, _, old := spreadFixture(t, h, false, 1)
			delete(old, "existing.go")
			old["a.go"] += "var roles = []string{\"newRole\"}\n"
			old["b.go"] += "const dispatchNewRole = 1\n"
			old["c.go"] += "func registerNewRole() {}\n"
			head := f.repo.commit("kindling/issue-7", old, "extend role lists")
			f.edit(func(st *ghState) { st.PR.Head.SHA = head })
			author := implemented(head, 0)
			author.Decisions = []roles.DecisionGroup{{Decision: "Add new role to registration and dispatch", Sites: []roles.DecisionSite{{Path: "a.go", Line: 4}, {Path: "b.go", Line: 4}, {Path: "c.go", Line: 4}}}}
			captured := spread.CaptureAuthorAccount(author.Decisions, func(site roles.DecisionSite) string {
				return strings.Split(old[site.Path], "\n")[site.Line-1]
			})
			author.DecisionAccount = &captured
			f.record(author)
			o := spreadObserve(t, f)
			if len(o.spreadHead.Candidates) != 1 || o.spreadHead.Candidates[0].Kind != spread.AuthorDecision {
				t.Fatalf("author candidate = %+v", o.spreadHead)
			}
			h.results = []string{mustJSON(scoutResult{Searched: []string{"role"}})}
			act := derive(o, f.s.config().Limits)
			if act.kind != actScout {
				t.Fatalf("first action = %+v", act)
			}
			if err := f.s.scoutJob(ctx, o, act); err != nil {
				t.Fatal(err)
			}
			o = spreadObserve(t, f)
			c := o.spreadHead.Candidates[0]
			a := answerSpread(c, "issue")
			a.Correction = &roles.SpreadCorrection{Title: "Centralize role registration", Kind: "task", Change: "Use one role registry while preserving dispatch and validation.", Acceptance: "A new role is registered and dispatched by extending one list.", Planning: "plan"}
			h.results = append(h.results, mustJSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{a}}))
			if derive(o, f.s.config().Limits).kind != actArchReview {
				t.Fatal("empty scout suppressed author decision")
			}
			if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
				t.Fatal(err)
			}
			if last := f.lastAttempt(config.RoleArchitecture); !last.archJudgment() || len(last.SpreadIdentities) != 1 {
				t.Fatalf("judgment = %+v", last)
			}
			if len(f.created()) != 0 || len(h.specs) != 2 {
				t.Fatal("expected one judgment and no eager draft")
			}
			f.repo.commit("main", map[string]string{"unrelated.txt": "new base\n"}, "advance base")
			f.repo.run(f.repo.origin, "checkout", "-q", "kindling/issue-7")
			f.repo.run(f.repo.origin, "rebase", "main")
			rebased := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
			f.repo.run(f.repo.origin, "checkout", "-q", "main")
			f.record(append(f.ledger(), rebasedRow(head, rebased))...)
			f.edit(func(st *ghState) { st.PR.Head.SHA = rebased })
			if o = spreadObserve(t, f); len(o.spreadHead.Candidates) != 0 {
				t.Fatalf("rebase repeated author judgment: %+v", o.spreadHead)
			}
			// A rename of the cited file also translates its identity and
			// leaves the original judgment key intact.
			f.repo.run(f.repo.origin, "checkout", "-q", "kindling/issue-7")
			f.repo.run(f.repo.origin, "mv", "a.go", "renamed.go")
			f.repo.run(f.repo.origin, "commit", "-m", "rename cited file")
			renamed := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
			f.repo.run(f.repo.origin, "checkout", "-q", "main")
			f.record(append(f.ledger(), rebasedRow(rebased, renamed))...)
			rebased = renamed
			f.edit(func(st *ghState) { st.PR.Head.SHA = rebased })
			if o = spreadObserve(t, f); len(o.spreadHead.Candidates) != 0 {
				t.Fatalf("rename repeated author judgment: %+v", o.spreadHead)
			}
			shifted := "package fixture\n\n// New context\nvar other = resolveOld()\nvar roles = []string{\"newRole\"}\n"
			edited := f.repo.commit("kindling/issue-7", map[string]string{"renamed.go": shifted}, "edit renamed file")
			if remove {
				f.record(append(f.ledger(), rebasedRow(rebased, edited))...)
			} else {
				// An ordinary implementer delivery has no From. Its fresh
				// account must still match through the earlier exact rename.
				fix := implemented(edited, 0)
				fix.Decisions = []roles.DecisionGroup{{
					Decision: author.Decisions[0].Decision,
					Sites: []roles.DecisionSite{
						{Path: "renamed.go", Line: 5}, {Path: "b.go", Line: 4}, {Path: "c.go", Line: 4},
					},
				}}
				captured := spread.CaptureAuthorAccount(fix.Decisions, func(site roles.DecisionSite) string {
					if site.Path == "renamed.go" {
						return strings.Split(shifted, "\n")[site.Line-1]
					}
					return strings.Split(old[site.Path], "\n")[site.Line-1]
				})
				fix.DecisionAccount = &captured
				f.record(append(f.ledger(), fix)...)
			}
			rebased = edited
			f.edit(func(st *ghState) { st.PR.Head.SHA = rebased })
			if o = spreadObserve(t, f); len(o.spreadHead.Candidates) != 0 {
				t.Fatalf("edit after rename repeated author judgment: %+v", o.spreadHead)
			}
			if remove {
				rebased = f.repo.commit("kindling/issue-7", map[string]string{"b.go": strings.Split(old["b.go"], "const dispatch")[0]}, "remove role dispatch")
				f.record(append(f.ledger(), rebasedRow(f.state().PR.Head.SHA, rebased))...)
			}
			f.repo.run(f.repo.origin, "merge", "--squash", "kindling/issue-7")
			f.repo.run(f.repo.origin, "commit", "-m", "squash")
			merged := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
			f.edit(func(st *ghState) {
				st.PR.Head.SHA = rebased
				st.PR.State = "closed"
				st.PR.Merged = true
				st.PR.MergeCommitSHA = merged
			})
			if !remove {
				// A merged list observation can omit the squash SHA. A
				// judgment on the PR head is insufficient to file or close.
				f.edit(func(st *ghState) { st.PR.MergeCommitSHA = "" })
				if err := f.reconcile(); err == nil || !strings.Contains(err.Error(), "no confirmed squash commit") {
					t.Fatalf("reconcile without squash SHA = %v", err)
				}
				if len(f.created()) != 0 || f.state().Issue.State != "open" || len(f.document().SpreadMerged) != 0 {
					t.Fatal("filed or saved merge evidence without a squash SHA")
				}
				v, err := f.s.gh.Observe(ctx, 7, branchName(7))
				if err != nil {
					t.Fatal(err)
				}
				f.edit(func(st *ghState) { st.PR.MergeCommitSHA = merged })
				// The detail endpoint has caught up while the list snapshot
				// still lacks the SHA. Reconciliation uses its pinned squash.
				observed, err := f.s.observeIssue(ctx, v, f.document())
				if err != nil || observed.spreadMerged == nil || observed.spreadMerged.Revision != merged || len(observed.archFollowUps) != 1 {
					t.Fatalf("recovering merge SHA: %+v, %v", observed.spreadMerged, err)
				}
			}
			f.must()
			f.must()
			want := 1
			if remove {
				want = 0
			}
			if len(f.created()) != want {
				t.Fatalf("filed %d, want %d", len(f.created()), want)
			}
			doc := f.document()
			key := spreadKey(a, 70)
			if !remove {
				if !strings.Contains(f.created()[0].Body, "renamed.go:5") {
					t.Fatalf("draft lacks translated evidence: %s", f.created()[0].Body)
				}
				cohort := doc.SpreadCohorts[70][key]
				if len(cohort) != 1 || cohort[0].Kind != spread.AuthorDecision || len(cohort[0].CheckedSites) != 3 || len(doc.SpreadPaths[70][key]) != 3 || !slices.Contains(doc.SpreadPaths[70][key], "renamed.go") {
					t.Fatalf("merged cohort = %+v", cohort)
				}
			}
			if doc.SpreadMerged[70].Revision != merged {
				t.Fatal("missing squash measurement")
			}
		})
	}
}

// An author account and a repeated replacement on one checked head must
// share a single review demand, even when the scout has no candidates.
func TestAuthorAndRepeatedSpreadOneJudgment(t *testing.T) {
	h := &scriptedReviewer{}
	f, head, _ := spreadFixture(t, h, false, 100)
	author := implemented(head, 0)
	author.Decisions = []roles.DecisionGroup{{Decision: "Select the resolver together", Sites: []roles.DecisionSite{{Path: "a.go", Line: 3}, {Path: "b.go", Line: 3}, {Path: "c.go", Line: 3}}}}
	captured := spread.CaptureAuthorAccount(author.Decisions, func(site roles.DecisionSite) string {
		return "var " + strings.TrimSuffix(site.Path, ".go") + " = resolveNew()"
	})
	author.DecisionAccount = &captured
	f.record(author)
	o := spreadObserve(t, f)
	if len(o.spreadHead.Candidates) != 2 || o.spreadHead.Candidates[0].Kind != spread.RepeatedEdit || o.spreadHead.Candidates[1].Kind != spread.AuthorDecision {
		t.Fatalf("mixed candidates = %+v", o.spreadHead.Candidates)
	}
	a := answerSpread(o.spreadHead.Candidates[0], "leave")
	a.Candidates = append(a.Candidates, roles.SpreadCitation{Candidate: o.spreadHead.Candidates[1].ID, Evidence: []string{"1", "2"}})
	h.results = []string{mustJSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{a}})}
	if derive(o, f.s.config().Limits).kind != actArchReview {
		t.Fatal("mixed head did not ask for judgment")
	}
	if err := f.s.archReviewJob(context.Background(), o, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 1 || !f.lastAttempt(config.RoleArchitecture).archJudgment() || f.next().kind != actReview {
		t.Fatal("mixed evidence did not settle in one judgment")
	}
}

// Legacy raw locations cannot authenticate text which may have been rewritten
// by the formatter before the checked commit was made.
func TestSpreadRejectsLegacyDecisionAccount(t *testing.T) {
	f, head, _ := spreadFixture(t, &scriptedReviewer{}, false, 100)
	f.configure(func(c *config.Config) { c.Spread.RepeatFiles = 5 })
	author := implemented(head, 0)
	author.Decisions = []roles.DecisionGroup{{Decision: "Legacy role", Sites: []roles.DecisionSite{{Path: "a.go", Line: 3}, {Path: "b.go", Line: 3}, {Path: "c.go", Line: 3}}}}
	f.record(author)
	got := spreadObserve(t, f).spreadHead
	if len(got.Discarded) != 3 || len(got.Candidates) != 0 {
		t.Fatalf("unverified account = %+v", got)
	}
}

// Recover the judged PR ref after its source branch and the mirror's copy
// disappear. A spread-only judgment must still file both kinds of evidence.
func TestSpreadRecoversDeletedPRHead(t *testing.T) {
	ctx := context.Background()
	h := &scriptedReviewer{}
	f, head, _ := spreadFixture(t, h, false, 100)
	author := implemented(head, 0)
	author.Decisions = []roles.DecisionGroup{{Decision: "Select the resolver together", Sites: []roles.DecisionSite{{Path: "a.go", Line: 3}, {Path: "b.go", Line: 3}, {Path: "c.go", Line: 3}}}}
	captured := spread.CaptureAuthorAccount(author.Decisions, func(site roles.DecisionSite) string {
		return "var " + strings.TrimSuffix(site.Path, ".go") + " = resolveNew()"
	})
	author.DecisionAccount = &captured
	f.record(author)
	o := spreadObserve(t, f)
	a := answerSpread(o.spreadHead.Candidates[0], "issue")
	a.Candidates = append(a.Candidates, roles.SpreadCitation{Candidate: o.spreadHead.Candidates[1].ID, Evidence: []string{"1", "2"}})
	a.Correction = &roles.SpreadCorrection{Title: "Share resolver registration", Kind: "task", Change: "Use one registration while retaining callers.", Acceptance: "All callers use one registration.", Planning: "plan"}
	h.results = []string{mustJSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{a}})}
	if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	if !f.lastAttempt(config.RoleArchitecture).archJudgment() {
		t.Fatal("missing judgment")
	}
	f.repo.run(f.repo.origin, "merge", "--squash", "kindling/issue-7")
	f.repo.run(f.repo.origin, "commit", "-m", "squash")
	merged := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	f.repo.run(f.repo.origin, "update-ref", "refs/pull/70/head", head)
	f.repo.run(f.repo.origin, "branch", "-D", "kindling/issue-7")
	if err := os.RemoveAll(f.repo.ws.mirror()); err != nil {
		t.Fatal(err)
	}
	f.repo.run("", "clone", "--no-local", "-q", "--bare", f.repo.origin, f.repo.ws.mirror())
	f.repo.run(f.repo.ws.mirror(), "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	if f.s.ws.hasCommit(ctx, head) {
		t.Fatal("rebuilt mirror already holds the PR head")
	}
	f.edit(func(st *ghState) { st.PR.State = "closed"; st.PR.Merged = true; st.PR.MergeCommitSHA = merged })
	f.must()
	f.must()
	if len(f.created()) != 1 || len(f.document().SpreadCohorts[70][spreadKey(a, 70)]) != 2 {
		t.Fatalf("lost recovered spread evidence: %+v", f.created())
	}
}

// Repeated-edit citations must use the actual remaining pair at its renamed
// path and shifted line.
func TestRepeatedSpreadMergeTranslatesCitation(t *testing.T) {
	ctx := context.Background()
	h := &scriptedReviewer{}
	f, _, old := spreadFixture(t, h, false, 100)
	for i := range 20 {
		old["a.go"] += fmt.Sprintf("const marker%d = %d\n", i, i)
	}
	f.repo.commit("main", map[string]string{"a.go": old["a.go"]}, "extend caller context")
	f.repo.run(f.repo.origin, "checkout", "-q", "kindling/issue-7")
	f.repo.run(f.repo.origin, "reset", "--hard", "main")
	f.repo.run(f.repo.origin, "checkout", "-q", "main")
	changed := map[string]string{}
	for _, path := range []string{"a.go", "b.go", "c.go", "d.go"} {
		changed[path] = strings.ReplaceAll(old[path], "resolveOld", "resolveNew")
	}
	head := f.repo.commit("kindling/issue-7", changed, "change resolvers")
	f.edit(func(st *ghState) { st.PR.Head.SHA = head })
	f.record(implemented(head, 0))
	o := spreadObserve(t, f)
	if len(o.spreadHead.Candidates) != 1 {
		t.Fatalf("expected repeated edit, got %+v", o.spreadHead.Candidates)
	}
	a := answerSpread(o.spreadHead.Candidates[0], "issue")
	a.Correction = &roles.SpreadCorrection{Title: "Centralize resolver", Kind: "task", Change: "Share resolver selection while preserving callers.", Acceptance: "All callers use one resolver.", Planning: "plan"}
	h.results = []string{mustJSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{a}})}
	if err := f.s.archReviewJob(ctx, o, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	if !f.lastAttempt(config.RoleArchitecture).archJudgment() {
		t.Fatal("missing judgment")
	}
	f.repo.run(f.repo.origin, "checkout", "-q", "kindling/issue-7")
	f.repo.run(f.repo.origin, "mv", "a.go", "renamed.go")
	f.repo.run(f.repo.origin, "commit", "-m", "rename")
	renamed := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	f.repo.run(f.repo.origin, "checkout", "-q", "main")
	edited := f.repo.commit("kindling/issue-7", map[string]string{"renamed.go": "// new header\n" + changed["a.go"]}, "shift quoted pair")
	f.record(append(f.ledger(), rebasedRow(head, renamed), rebasedRow(renamed, edited))...)
	f.repo.run(f.repo.origin, "merge", "--squash", "kindling/issue-7")
	f.repo.run(f.repo.origin, "commit", "-m", "squash")
	merged := f.repo.run(f.repo.origin, "rev-parse", "HEAD")
	f.edit(func(st *ghState) {
		st.PR.Head.SHA = edited
		st.PR.State = "closed"
		st.PR.Merged = true
		st.PR.MergeCommitSHA = merged
	})
	f.must()
	f.must()
	filed := f.created()
	if len(filed) != 1 || !strings.Contains(filed[0].Body, "renamed.go:4") || strings.Contains(filed[0].Body, "a.go:3") || strings.Contains(filed[0].Body, "Affected paths: a.go") {
		t.Fatalf("filed stale or missing citation: %+v", filed)
	}
}
