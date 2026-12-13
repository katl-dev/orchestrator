package control

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const makeNit = "sed -i '1s/^line/Line/' a.go"

func nitFixture(t *testing.T, h *scriptedReviewer) (*fixture, string) {
	t.Helper()
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Slots = 1
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.s.config().Roles[config.RoleRechecker] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.edit(func(st *ghState) { st.TrackPR = true })
	f.record(Attempt{Role: config.RoleImplementer, Profile: "two/d/low", Outcome: outcomeDone, Head: head})
	return f, head
}

func nitFixerDone() string { return mustJSON(implementerResult{Status: outcomeDone}) }

func nitVerdict(verdict string) string {
	return mustJSON(recheckerResult{Verdict: verdict, Summary: "Judged the listed edit."})
}

func requireDroppedNit(t *testing.T, f *fixture, head, why string) {
	t.Helper()
	reviews := f.postedReviews()
	r := reviews[len(reviews)-1]
	if r.Head != head || r.Nits.Status != nitDropped || !strings.Contains(r.Nits.Reason, why) {
		t.Fatalf("review = %+v, want dropped nits on %s with reason %q", r, head, why)
	}
	for _, c := range f.state().Comments[70] {
		if strings.Contains(c.Body, "### Dropped nits") &&
			strings.Contains(c.Body, "a.go:1") && strings.Contains(c.Body, why) &&
			strings.Contains(c.Body, r.Findings[0].Body) {
			return
		}
	}
	t.Fatalf("the review comment is missing the dropped nit or its reason: %+v", f.state().Comments[70])
}

// Reject merging before nits settle, testing a different head than the one
// pushed, re-reviewing the edit, and losing the approving review's follow-ups.
func TestNitEditCarriesApprovalAndFollowUps(t *testing.T) {
	raw := reviewResultJSON(outcomeApprove, nitAt("a.go", 1), followUpAt("a.go", 2, leaseDraft()))
	h := &scriptedReviewer{
		results: []string{raw, confirmReview(raw), nitFixerDone(), nitVerdict(outcomeHolds)},
		scripts: []string{"", "", makeNit},
	}
	f, start := nitFixture(t, h)
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	requireNext(t, f, actNits)
	if merged(f.state()) {
		t.Fatal("merged with unsettled nits")
	}
	f.must()
	f.s.jobs.Wait()
	fixed := f.repo.run(f.repo.origin, "rev-parse", branchName(7))
	if fixed == start || !strings.HasPrefix(f.repo.run(f.repo.origin, "show", fixed+":a.go"), "Line 1\n") {
		t.Fatalf("nit edit was not pushed: %s", fixed)
	}
	if f.repo.run(f.repo.origin, "show", "-s", "--format=%P%n%B", fixed) != f.repo.run(f.repo.origin, "show", "-s", "--format=%P%n%B", start) {
		t.Fatal("nit edit must amend the last commit and keep its message")
	}
	fixer, checker := f.lastAttempt(config.RoleFixer), f.lastAttempt(config.RoleRechecker)
	if !fixer.Nit || !checker.Nit || checker.Profile != "two/d/low" || len(h.specs) != 4 ||
		!strings.Contains(h.specs[2].Brief, `"text":"line 1"`) || !strings.Contains(h.specs[3].Brief, `"replace":["Line 1"]`) {
		t.Fatalf("expected one nit fixer and an independent re-checker with the same nit list, got %+v and %+v", fixer, checker)
	}
	requireNext(t, f, actMerge)
	f.must()
	if f.mergedHead() != fixed {
		t.Fatalf("merged %s, want nit head %s", f.mergedHead(), fixed)
	}
	f.edit(func(st *ghState) {
		st.PR.Head.SHA, st.PR.State, st.PR.Merged = fixed, "closed", true
	})
	f.must()
	if filed := f.created(); len(filed) != 1 || filed[0].Title != leaseDraft().Title {
		t.Fatalf("filed = %+v, want approving review's follow-up", filed)
	}
}

func (f *fixture) seedPendingNit(head string) {
	f.t.Helper()
	finding := nitAt("a.go", 1)
	line := "line 1"
	finding.Edits = []templateLineEdit{{At: finding.Location, Text: &line, Replace: []string{"Line 1"}}}
	f.seedReview(Review{Head: head, Verdict: outcomeApprove, Profile: "two/c/low", Findings: []Finding{finding}, Nits: reviewNits{Status: nitPending}})
}

// Reject checking the diff before fix commands, escalating an optional job,
// accepting a stale verdict, or repeating an interrupted nit fixer.
func TestNitEditDropsAndMergesApprovedHead(t *testing.T) {
	need := Need{Kind: needMaintainer, Summary: "Needs judgment", What: "The edit is ambiguous.", Why: "It changes the meaning.", Category: "requirement", Do: "Choose the meaning."}
	for _, tc := range []struct {
		name, script, result, reason string
		fix                          bool
		prior                        string
		checker                      string
	}{
		{name: "uncited line", script: makeNit + "; echo 'extra' >> a.go", result: nitFixerDone(), reason: "unlisted diff line"},
		{name: "fix command touches uncited line", script: makeNit, result: nitFixerDone(), reason: "unlisted diff line", fix: true},
		{name: "maintainer need", result: mustJSON(implementerResult{Status: outcomeStopped, Need: need}), reason: "Needs judgment"},
		{name: "harness failure with earlier failure", script: "exit 1", result: nitFixerDone(), reason: "failed", prior: outcomeFailed},
		{name: "stale", script: makeNit, result: nitFixerDone(), reason: "stale", checker: outcomeStale},
		{name: "abandoned", reason: "interrupted", prior: outcomeAbandoned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &scriptedReviewer{}
			if tc.result != "" {
				h.results, h.scripts = []string{tc.result}, []string{tc.script}
			}
			if tc.checker != "" {
				h.results = append(h.results, nitVerdict(tc.checker))
			}
			f, head := nitFixture(t, h)
			f.seedPendingNit(head)
			if tc.fix {
				f.s.config().Commands.Fix = [][]string{{"bash", "-ec", "echo 'extra' >> a.go"}}
			}
			if tc.prior != "" {
				f.seed(func(d *issueDocument) {
					d.Ledger.Attempts = append(d.Ledger.Attempts, Attempt{
						Role: config.RoleFixer, Outcome: tc.prior, From: head, Nit: tc.prior == outcomeAbandoned, Started: time.Now(),
					})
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
			if tc.name == "maintainer need" && f.lastAttempt(config.RoleFixer).Outcome != outcomeNotMechanical {
				t.Fatal("the optional fixer need must end as not mechanical")
			}
			if tc.prior == outcomeFailed && f.lastAttempt(config.RoleFixer).Profile != "two/c/low" {
				t.Fatal("the nit fixer must use the first profile")
			}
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

	o.ledger.Attempts = []Attempt{{Role: config.RoleFixer, Nit: true, Outcome: outcomeDone, From: "start", Head: "h"}}
	o.groupFailed = []github.Job{{Name: "merge group"}}
	if act := step(o, testLimits); act.kind != actImplement {
		t.Fatalf("merge-group failure on a nit head: %v", act)
	}
}

// Reject using the ordinary conflict or CI-fix route for a failed nit head
// and recording the restoration as a rewrite back to its own ancestor.
func TestNitCIFailureRestoresApprovedHead(t *testing.T) {
	for _, movedBase := range []bool{false, true} {
		t.Run(fmt.Sprintf("behind-and-conflicting=%t", movedBase), func(t *testing.T) {
			h := &scriptedReviewer{results: []string{nitFixerDone(), nitVerdict(outcomeHolds)}, scripts: []string{makeNit}}
			f, start := nitFixture(t, h)
			f.seedPendingNit(start)
			f.must()
			f.s.jobs.Wait()
			fixed := f.repo.run(f.repo.origin, "rev-parse", branchName(7))
			if fixed == start {
				t.Fatal("fixture never pushed the edit")
			}
			f.edit(func(st *ghState) {
				st.MainSHA = fixed
				st.MainJobs = []github.Job{{Name: "validate", Status: "completed", Conclusion: "failure"}}
				if movedBase {
					st.Behind, st.PR.Mergeable, st.PR.MergeableState = 1, new(bool), "dirty"
				}
			})
			requireNext(t, f, actRestoreNits)
			f.must()
			f.s.jobs.Wait()
			requireDroppedNit(t, f, start, "validate")
			if f.repo.run(f.repo.origin, "rev-parse", branchName(7)) != start || f.document().Ledger.rewriteOf(start, fixed) {
				t.Fatal("the original head must be restored without a rewrite edge")
			}
			f.edit(func(st *ghState) {
				st.Behind, st.PR.Mergeable, st.PR.MergeableState = 0, nil, ""
			})
			requireNext(t, f, actMerge)
			f.must()
			if f.mergedHead() != start || len(h.specs) != 2 {
				t.Fatalf("merged %s after %d launches, want %s after two", f.mergedHead(), len(h.specs), start)
			}
		})
	}
}

// Reject losing the approval when the edit's push landed before a restart,
// and retrying nits when observation says the push never reached the branch.
func TestNitPushRecovery(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(fmt.Sprintf("landed=%t", landed), func(t *testing.T) {
			h := &scriptedReviewer{results: []string{nitFixerDone(), nitVerdict(outcomeHolds)}, scripts: []string{makeNit}}
			f, start := nitFixture(t, h)
			f.seedPendingNit(start)
			hook := filepath.Join(f.repo.origin, ".git", "hooks", "pre-receive")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.s.nitJob(ctx, o); err == nil {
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
				if err := f.s.ws.push(ctx, f.s.ws.mirror(), branchName(7), start, want); err != nil {
					t.Fatal(err)
				}
			}
			f.reopenStore()
			f.must()
			f.s.jobs.Wait()
			if f.mergedHead() != want || len(h.specs) != 2 || f.document().Push != nil {
				t.Fatalf("merged %s after %d launches, want %s after two and no pending push", f.mergedHead(), len(h.specs), want)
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
	f.Edits = []templateLineEdit{{At: f.Location, Replace: []string{"\t// a < b && b > c"}}}
	list, edits, err := nitList([]Finding{f})
	if err != nil || !strings.Contains(list, `"text":null,"replace":["\t// a < b && b > c"]`) ||
		len(edits) != 1 || edits[0].Text != nil || edits[0].Replace[0] != f.Edits[0].Replace[0] {
		t.Fatalf("list = %q, edits = %+v, error = %v", list, edits, err)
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
