package control

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/prlabels"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func TestKindlingAsksTheMaintainerToApproveItself(t *testing.T) {
	for name, tt := range map[string]struct {
		title string
		edit  func(*testing.T) func(string)
		path  string // the kindling path touched, or "" when kindling merges
	}{
		"role instructions": {"docs", func(t *testing.T) func(string) { return write(t, "kindling/roles/implementer.md") }, "kindling/roles/implementer.md"},
		"example config":    {"docs", func(t *testing.T) func(string) { return write(t, "kindling/kindling.example.toml") }, "kindling/kindling.example.toml"},
		"among other files": {"docs", func(t *testing.T) func(string) {
			return func(dir string) { write(t, "docs/a.md")(dir); write(t, "kindling/main.go")(dir) }
		}, "kindling/main.go"},
		"moved out": {"docs", func(t *testing.T) func(string) {
			return func(dir string) {
				if err := os.Rename(filepath.Join(dir, "kindling/main.go"), filepath.Join(dir, "main.go")); err != nil {
					t.Fatal(err)
				}
			}
		}, "kindling/main.go"},
		"deleted": {"docs", func(t *testing.T) func(string) {
			return func(dir string) { _ = os.Remove(filepath.Join(dir, "kindling/main.go")) }
		}, "kindling/main.go"},
		"about kindling, changes none": {"Fix kindling", func(t *testing.T) func(string) { return write(t, "docs/kindling/notes.md") }, ""},
		"similar name":                 {"docs", func(t *testing.T) func(string) { return write(t, "kindling-notes/a.md") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.edit(func(st *githubtest.State) { st.Issue.Title = tt.title })
			f.approvedPR(tt.edit(t))
			f.must()
			st := f.state()
			if tt.path == "" {
				if !githubtest.MergeRequested(st) || f.prLabelled() || len(f.requests()) != 0 {
					t.Fatalf("writes = %q", st.Writes)
				}
				return
			}
			assertNotHeld(t, f)
			if githubtest.MergeRequested(st) || !f.prLabelled() || len(f.requests()) != 1 {
				t.Fatalf("writes = %q", st.Writes)
			}
			for _, want := range []string{"`" + tt.path + "`", "approving review", "gh pr merge 70 --repo o/r --squash", "closes #7", "rebuild"} {
				if !strings.Contains(f.requests()[0], want) {
					t.Errorf("request lacks %q:\n%s", want, f.requests()[0])
				}
			}
			if st.PR.Draft || !slices.Contains(st.Writes, "POST graphql") {
				t.Errorf("left in draft: %q", st.Writes)
			}
		})
	}
}

// With maintainer_merges off, config leaves no path as kindling's, and a change
// to kindling merges like any other.
func TestKindlingMergesItselfWithoutSelfPaths(t *testing.T) {
	f := newFixture(t)
	f.s.config().Self = config.Self{}
	f.approvedPR(write(t, "kindling/main.go"))

	f.must()

	if st := f.state(); !githubtest.MergeRequested(st) || f.prLabelled() || len(f.requests()) != 0 {
		t.Fatalf("writes = %q", st.Writes)
	}
}

func TestWaitingForTheMaintainersMerge(t *testing.T) {
	waiting := func(t *testing.T) (*fixture, string) {
		f := newFixture(t)
		head := f.approvedPR(write(t, "kindling/main.go"))
		f.must()
		return f, head
	}
	t.Run("removing the label makes nothing mergeable", func(t *testing.T) {
		f, _ := waiting(t)
		f.edit(func(st *githubtest.State) { st.PR.Labels = nil })
		f.must()
		f.must()
		if githubtest.MergeRequested(f.state()) || !f.prLabelled() || len(f.requests()) != 1 {
			t.Errorf("writes = %q", f.state().Writes)
		}
	})
	t.Run("a pull request that stops changing kindling loses the label", func(t *testing.T) {
		f := newFixture(t)
		f.approvedPR(write(t, "docs/a.md"))
		f.edit(func(st *githubtest.State) { st.PR.Labels = []github.Label{{Name: prlabels.MaintainerMerge}} })
		f.must()
		if f.prLabelled() {
			t.Error("label kept")
		}
	})
	t.Run("it is still rebased when behind", func(t *testing.T) {
		f, _ := waiting(t)
		f.edit(func(st *githubtest.State) { st.Behind = 1 })
		if got := f.next(); got.Kind != decide.ActRebase {
			t.Errorf("next = %v (%s)", got.Kind, got.Reason)
		}
	})
	t.Run("a rebased head is not asked about again", func(t *testing.T) {
		f, head := waiting(t)
		r := f.repo
		r.Run(r.Origin, "checkout", "-q", "kindling/issue-7")
		r.Run(r.Origin, "commit", "-q", "--amend", "-m", "rebased")
		rebased := r.Run(r.Origin, "rev-parse", "HEAD")
		r.Run(r.Origin, "checkout", "-q", "main")
		f.edit(func(st *githubtest.State) { st.PR.Head.SHA = rebased; st.Comments[7] = nil })
		f.record(decidetest.Implemented(head, 1), decidetest.RebasedRow(head, rebased))
		f.approve(rebased)
		f.must()
		if got := f.next(); got.Kind != decide.ActWait || len(f.requests()) != 1 {
			t.Errorf("next = %v, %d requests", got.Kind, len(f.requests()))
		}

		// A head the author changed is a new thing to read.
		again := decidetest.Implemented(rebased, 1)
		again.Started = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
		f.edit(func(st *githubtest.State) { st.Comments[7] = nil })
		f.record(again)
		f.must()
		if len(f.requests()) != 2 {
			t.Errorf("%d requests after the author changed the head", len(f.requests()))
		}
	})
	for name, tt := range map[string]struct {
		author string
		old    bool
		want   decide.ActionKind
	}{
		"a comment since the request is a change request": {"me", false, decide.ActImplement},
		"an outsider's comment is not":                    {"someone", false, decide.ActWait},
		"an earlier comment is not":                       {"me", true, decide.ActWait},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := waiting(t)
			f.edit(func(st *githubtest.State) {
				st.AddComment(70, tt.author, "please rename it")
				if tt.old {
					st.Comments[70][len(st.Comments[70])-1].CreatedAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				}
			})
			if got := f.next(); got.Kind != tt.want {
				t.Errorf("next = %v (%s), want %v", got.Kind, got.Reason, tt.want)
			}
		})
	}
}

// A failure at any write of asking, whether or not it took effect, ends in the
// label, one request and no merge.
func TestAskingToMergeRepeats(t *testing.T) {
	for at := 1; at <= 3; at++ {
		for _, lost := range []bool{false, true} {
			t.Run(strconv.Itoa(at)+" lost="+strconv.FormatBool(lost), func(t *testing.T) {
				f := newFixture(t)
				f.approvedPR(write(t, "kindling/main.go"))
				f.edit(func(st *githubtest.State) {
					// Keep fault injection on the three writes required for approval.
					st.PR.Labels = append(st.PR.Labels, github.Label{Name: "kindling/status/Needs approval"})
					st.FailAt, st.Lost = len(st.Writes)+at, lost
				})
				if err := f.reconcile(); err == nil {
					t.Fatalf("write %d did not fail: %q", at, f.state().Writes)
				}
				f.must()
				f.must()
				if githubtest.MergeRequested(f.state()) || !f.prLabelled() || len(f.requests()) != 1 {
					t.Errorf("%d requests, writes %q", len(f.requests()), f.state().Writes)
				}
			})
		}
	}
}

// Reject posting a pointer before the statement has a URL, reposting comments
// after a lost response, or skipping the PR label once the issue has it.
func TestHandOverRepeats(t *testing.T) {
	writes := []string{
		"POST issues/7/comments",
		"POST issues/70/comments",
		"POST issues/7/labels",
		"POST issues/70/labels",
		"POST issues/7/comments", // ledger display
	}
	for at := 1; at <= len(writes); at++ {
		for _, lost := range []bool{false, true} {
			t.Run(strconv.Itoa(at)+" lost="+strconv.FormatBool(lost), func(t *testing.T) {
				f := newFixture(t)
				f.initStore()
				f.addOpenPR()
				f.record(decidetest.FailedImpl("", 1), decidetest.FailedImpl("", 1))
				f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = at, lost })
				if err := f.reconcile(); err == nil {
					t.Fatalf("write %d did not fail: %q", at, f.state().Writes)
				}
				doc := f.document()
				if at < len(writes) && (!doc.Ledger.Raised() || doc.Ledger.Last().PR != 70) {
					t.Fatalf("interrupted handoff has last entry %+v, want raised with PR #70", doc.Ledger.Last())
				}
				if len(doc.Statements) != 1 {
					t.Fatalf("interrupted handoff stored %d statements", len(doc.Statements))
				}
				original := doc.Statements[0].Display.Text()
				if got := f.state().Writes; !slices.Equal(got, writes[:at]) {
					t.Fatalf("writes before recovery = %q, want %q", got, writes[:at])
				}

				f.reopenStore()
				f.must()
				f.must()
				assertOutcomes(t, f, "failed failed escalated")
				if !slices.Equal(f.statements(), []string{original}) || !strings.Contains(original, "**Then** remove the `kindling/action-needed` label from this issue and from #70.") || !slices.Equal(f.labels(), []string{issue.LabelActionNeeded}) || !slices.Equal(f.prLabels(), []string{issue.LabelActionNeeded}) {
					t.Fatalf("statements %q, issue labels %q, PR labels %q, ledger %q", f.statements(), f.labels(), f.prLabels(), f.outcomes())
				}
				hold := f.ledger()[2]
				statement := f.state().Comments[7][0]
				if hold.PR != 70 || hold.Statement.Cause != ledger.CauseHarness || hold.Statement.URL != statement.HTMLURL {
					t.Errorf("recorded hold for PR %d with statement %+v, want PR #70 and %s", hold.PR, hold.Statement, statement.HTMLURL)
				}
				pointers := f.pointers()
				if len(pointers) != 1 || !strings.HasPrefix(pointers[0].Body, "## Action needed on #7: the harness keeps failing\n") ||
					!strings.Contains(pointers[0].Body, "[the statement on #7]("+statement.HTMLURL+")") ||
					!strings.Contains(pointers[0].Body, issue.KeyMarker(issue.KindPointer, ledger.TimeKey(hold.Statement.Raised))) {
					t.Errorf("pointers = %+v, want one pointing to %s", pointers, statement.HTMLURL)
				}
				expected := slices.Clone(writes)
				if !lost {
					expected = slices.Insert(expected, at, writes[at-1])
				}
				if got := f.state().Writes; !slices.Equal(got, expected) {
					t.Errorf("completed writes = %q, want %q", got, expected)
				}
			})
		}
	}
}

// Reject releasing the hold while either object still carries the label.
func TestHoldReleaseRequiresBothLabelsRemoved(t *testing.T) {
	for _, issueFirst := range []bool{true, false} {
		t.Run("issue first="+strconv.FormatBool(issueFirst), func(t *testing.T) {
			f := newFixture(t)
			f.addOpenPR()
			f.record(decidetest.FailedImpl("", 1), decidetest.FailedImpl("", 1))
			f.must()

			removeIssue := func() { f.removeLabel(issue.LabelActionNeeded) }
			removePR := func() { f.removePRLabel(issue.LabelActionNeeded) }
			first, second := removeIssue, removePR
			if !issueFirst {
				first, second = second, first
			}
			first()
			f.must()
			assertOutcomes(t, f, "failed failed escalated")
			if f.next().Kind != decide.ActNone {
				t.Fatalf("removing one label changed the hold: %q", f.outcomes())
			}
			second()
			f.must()
			failures, _ := f.document().Ledger.TrailingHarnessFailures()
			assertOutcomes(t, f, "failed failed escalated released")
			if failures != 0 {
				t.Errorf("removing both labels did not grant a fresh allowance: %q", f.outcomes())
			}
		})
	}
}

// Reject reading only the open pull request, which releases the hold when the
// pull request that alone carries the label closes or merges.
func TestHoldOutlivesItsPullRequest(t *testing.T) {
	byHand := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.addOpenPR()
		f.edit(func(st *githubtest.State) { st.AddPRLabel(issue.LabelActionNeeded, "a") })
		f.must()
		assertOutcomes(t, f, "escalated")
		return f
	}
	byKindling := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.addOpenPR()
		f.record(decidetest.FailedImpl("", 1), decidetest.FailedImpl("", 1))
		f.must()
		f.removeLabel(issue.LabelActionNeeded)
		return f
	}
	// The label reaches the pull request after the hold was recorded without it.
	late := func(t *testing.T) *fixture {
		f := newFixture(t, issue.LabelActionNeeded)
		f.addOpenPR()
		f.must()
		f.edit(func(st *githubtest.State) { st.AddPRLabel(issue.LabelActionNeeded, "a") })
		f.must()
		assertOutcomes(t, f, "escalated")
		f.removeLabel(issue.LabelActionNeeded)
		return f
	}
	merge := func(f *fixture) {
		f.edit(func(st *githubtest.State) { st.PR.State, st.PR.Merged = "closed", true })
	}
	// Another pull request on the branch hides the recorded one from the observation.
	replace := func(f *fixture) { f.replacePR(71) }
	replaceWithHold := func(f *fixture) {
		f.t.Helper()
		replace(f)
		f.edit(func(st *githubtest.State) { st.AddPRLabel(issue.LabelActionNeeded, "a") })
		f.must()
		hold := f.document().Ledger.Last()
		if got := hold.CoveredHoldPRs(); hold.PR != 70 || !slices.Equal(got, []int{70, 71}) {
			f.t.Fatalf("hold covers %v with original PR %d, want [70 71] with original PR 70", got, hold.PR)
		}
	}
	removeOldLabel := func(f *fixture) {
		f.edit(func(st *githubtest.State) {
			old := &st.OtherPRs[0]
			old.Labels = st.DropLabel(old.Number, old.Labels, issue.LabelActionNeeded, "a")
		})
	}
	for _, tt := range []struct {
		name  string
		start func(*testing.T) *fixture
		end   func(*fixture)
	}{
		{"applied by hand, closed", byHand, (*fixture).closePR},
		{"applied by hand, merged", byHand, merge},
		{"applied by hand, replaced", byHand, replace},
		// Reject recording the replacement only after the old label is gone,
		// or only while the replacement is still open.
		{"old label removed before replacement closes", byHand, func(f *fixture) {
			replaceWithHold(f)
			removeOldLabel(f)
			f.closePR()
		}},
		{"old label removed after replacement closes", byHand, func(f *fixture) {
			replaceWithHold(f)
			f.closePR()
			f.must()
			removeOldLabel(f)
		}},
		// Reject replacing the original PR or stopping at the first missing PR.
		{"replacement label removed first", byHand, func(f *fixture) {
			replaceWithHold(f)
			f.closePR()
			f.removePRLabel(issue.LabelActionNeeded)
		}},
		{"original pull request is missing", byHand, func(f *fixture) {
			replaceWithHold(f)
			f.closePR()
			f.edit(func(st *githubtest.State) { st.OtherPRs = nil })
		}},
		{"raised by kindling, closed", byKindling, (*fixture).closePR},
		{"raised by kindling, merged", byKindling, merge},
		{"added late, closed", late, (*fixture).closePR},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.start(t)
			tt.end(f)
			before := f.outcomes()
			f.must()
			f.must()
			assertOutcomes(t, f, before)
			if act := f.next(); act.Kind != decide.ActNone {
				t.Fatalf("next = %v (%s), want none while the pull request carries the label", act.Kind, act.Reason)
			}

			f.edit(func(st *githubtest.State) {
				pr := st.PR
				if len(st.OtherPRs) > 0 && st.OtherPRs[0].HasLabel(issue.LabelActionNeeded) {
					pr = &st.OtherPRs[0]
				}
				pr.Labels = st.DropLabel(pr.Number, pr.Labels, issue.LabelActionNeeded, "a")
			})
			f.must()
			assertOutcomes(t, f, before+" released")
		})
	}
}

// Reject adding back a label the maintainer removed before the hold was
// recorded, and still trying the other label, whose failure would keep the
// hold from ever being released.
func TestHalfRaisedHoldKeepsLabelRemoval(t *testing.T) {
	for _, tt := range []struct {
		name   string
		failOn string
		lost   bool
		posts  int // attempts to label the pull request
	}{
		{"pull request label refused", "POST issues/70/labels", false, 1},
		{"issue label response lost", "POST issues/7/labels", true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.addOpenPR()
			f.record(decidetest.FailedImpl("", 1), decidetest.FailedImpl("", 1))
			f.edit(func(st *githubtest.State) {
				st.FailOn, st.Lost = tt.failOn, tt.lost
				if tt.lost {
					st.EventTime = time.Now().UTC().Truncate(time.Second)
				}
			})
			if err := f.reconcile(); err == nil {
				t.Fatalf("the label write did not fail: %q", f.state().Writes)
			}
			assertHeld(t, f)
			if !f.document().Ledger.Raised() {
				t.Fatalf("ledger %q, want a half-raised hold", f.outcomes())
			}

			f.removeLabel(issue.LabelActionNeeded)
			f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues/70/labels", false })
			f.must()
			assertOutcomes(t, f, "failed failed escalated")
			if !f.s.queued(7) {
				t.Error("the recorded hold did not queue the pass that releases it")
			}
			if number, pr := f.writes("POST issues/7/labels"), f.writes("POST issues/70/labels"); number != 1 || pr != tt.posts {
				t.Errorf("%d issue and %d pull request label writes, want 1 and %d", number, pr, tt.posts)
			}
			f.edit(func(st *githubtest.State) { st.FailOn = "" })
			f.must()
			assertOutcomes(t, f, "failed failed escalated released")
			assertNotHeld(t, f)
		})
	}
	t.Run("only one of two labels removed", func(t *testing.T) {
		f := newFixture(t)
		f.addOpenPR()
		f.record(decidetest.FailedImpl("", 1), decidetest.FailedImpl("", 1))
		f.edit(func(st *githubtest.State) { st.EventTime = time.Now().UTC().Truncate(time.Second) })
		f.must()
		// Both labels landed and the write that records the hold did not.
		f.seed(func(d *issue.Document) { d.Ledger.Last().Outcome = ledger.OutcomeRaised })
		f.removePRLabel(issue.LabelActionNeeded)
		f.must()
		f.must()
		assertOutcomes(t, f, "failed failed escalated")
		assertHeld(t, f)
		if f.state().PR.HasLabel(issue.LabelActionNeeded) {
			t.Error("the removed pull request label was added again")
		}
	})
}

// Reject taking the removal that released an earlier hold for a removal during
// this raise.
func TestLaterHoldAddsItsLabels(t *testing.T) {
	f := newFixture(t)
	f.addOpenPR()
	f.record(decidetest.FailedImpl("", 1), decidetest.FailedImpl("", 1))
	f.edit(func(st *githubtest.State) { st.EventTime = time.Now().UTC().Truncate(time.Second) })
	f.must()
	f.removeLabel(issue.LabelActionNeeded)
	f.removePRLabel(issue.LabelActionNeeded)
	f.must()
	assertOutcomes(t, f, "failed failed escalated released")

	f.seed(func(d *issue.Document) {
		for range 2 {
			a := decidetest.FailedImpl("", 1)
			a.Started = time.Now()
			d.Ledger.Attempts = append(d.Ledger.Attempts, a)
		}
	})
	f.must()
	assertOutcomes(t, f, "failed failed escalated released failed failed escalated")
	assertHeld(t, f)
	if !f.state().PR.HasLabel(issue.LabelActionNeeded) {
		t.Errorf("PR labels = %q, want the later hold's label", f.prLabels())
	}
}

// Reject copying a manual hold onto the issue or starting one from a closed PR.
func TestHandAppliedPullRequestHold(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run("closed="+strconv.FormatBool(closed), func(t *testing.T) {
			f := newFixture(t)
			f.addOpenPR()
			f.edit(func(st *githubtest.State) { st.PR.Labels = []github.Label{{Name: issue.LabelActionNeeded}} })
			if closed {
				f.closePR()
				if act := f.next(); act.Kind != decide.ActPlan {
					t.Fatalf("closed PR yielded %v, want plan", act.Kind)
				}
				f.must()
				assertOutcomes(t, f, "")
			} else {
				f.must()
				assertOutcomes(t, f, "escalated")
				if f.ledger()[0].Statement.Cause != ledger.CauseManual || f.next().Kind != decide.ActNone {
					t.Errorf("open PR did not record a manual hold: ledger %q", f.outcomes())
				}
			}
			assertNoStatements(t, f)
			if len(f.pointers()) != 0 || len(f.labels()) != 0 || f.writes("POST issues/7/labels") != 0 || f.writes("POST issues/70/labels") != 0 {
				t.Errorf("manual label produced writes %q", f.state().Writes)
			}
		})
	}
}

func TestHandAppliedHold(t *testing.T) {
	f := newFixture(t, issue.LabelActionNeeded)
	f.must()
	before := len(f.state().Writes)
	f.must()
	assertOutcomes(t, f, "escalated")
	assertNoStatements(t, f)
	if f.ledger()[0].Statement.Cause != ledger.CauseManual || len(f.state().Writes) != before {
		t.Fatalf("ledger %q, writes %q", f.outcomes(), f.state().Writes)
	}
	f.removeLabel(issue.LabelActionNeeded)
	f.must()
	assertOutcomes(t, f, "escalated released")
	if f.next().Kind != decide.ActPlan {
		t.Errorf("ledger %q, next %v", f.outcomes(), f.next().Kind)
	}
}

func TestRefusedDecisionReturnsToTriage(t *testing.T) {
	// A missing issue must not cause repeated lookups, and a transitive cycle
	// must be refused before writing the link.
	for _, tc := range []struct {
		name, problem string
		limit         int
	}{
		{"closed", "#9 is not an open issue", 2},
		{"closed with triage spent", "#9 is not an open issue", 1},
		{"missing", "#9 does not exist", 2},
		{"transitive cycle", "it would close a cycle", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t)
			f.s.config().Limits.Triages = tc.limit
			switch tc.name {
			case "closed", "closed with triage spent":
				f.add(github.Issue{Number: 9, State: "closed"})
			case "transitive cycle":
				f.add(github.Issue{Number: 8})
				f.add(github.Issue{Number: 9})
				f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{9: {8}, 8: {7}} })
			}
			f.record(
				decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "cannot finish linking leases"}),
				decidetest.TriageRow(ledger.Triage{Action: ledger.TriageExisting, Issue: 9, Reason: "another issue settles it"}),
			)
			f.must()

			assertOutcomes(t, f, "stopped done refused")
			assertNoStatements(t, f)
			if len(f.labels()) != 0 || len(f.state().Edges[7]) != 0 {
				t.Fatalf("ledger %q, labels %q, statements %q, edges %v", f.outcomes(), f.labels(), f.statements(), f.state().Edges)
			}
			next := f.next()
			if next.Kind != decide.ActTriage || decidetest.TriageOf(next.Job).Final != (tc.limit == 1) ||
				!strings.Contains(next.Reason, "cannot finish linking leases") ||
				!strings.Contains(next.Reason, "Kindling could not carry out the previous decision (existing):") ||
				!strings.Contains(next.Reason, tc.problem) {
				t.Errorf("next = %+v, want triage with the refusal, final = %v", next, tc.limit == 1)
			}
			if f.s.queueLen() != 1 {
				t.Error("refusal did not queue the issue for triage")
			}
		})
	}
}
