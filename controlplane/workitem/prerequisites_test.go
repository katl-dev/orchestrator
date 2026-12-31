package workitem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const namedStop = "Blocked by #52, #54, #56: The fixture needs a separate change."

func namedStopReport(t *testing.T, author controlplane.LeaseGrant) controlplane.AttemptReport {
	t.Helper()
	report := reportStop(t, author, "prerequisite", "")
	report.Result.Body = bytes.Replace(report.Result.Body, []byte(stopMissing), []byte(namedStop), 1)
	report.Result.Body = bytes.Replace(report.Result.Body, []byte(`"issue":null`), []byte(`"issue":52`), 1)
	return report
}

func prerequisiteFixture(t *testing.T, withPR bool, generation int, spendTriage bool) (triageFixture, *stopHoldGitHub, controlplane.LeaseGrant) {
	t.Helper()
	f := setup(t, "[work]\ntriages = 1\n")
	holds := f.setupStopHolds()
	f.restart()
	next := int64(2)
	if spendTriage {
		triage := f.triageWorkStop()
		f.reportTriage(triage, retryDecision)
		f.pass()
		next = 4
	} else {
		f.planFirst()
	}
	author := f.grant(implementer, next)
	if spendTriage {
		f.pass() // Let the prior retry observe its author grant.
	}
	if withPR {
		f.repo.branch = "head"
		f.repo.prs = []github.PR{{Number: disposedPR, State: "OPEN", HeadRef: Branch(issueNumber), HeadOID: "head", BaseRef: "main", Author: github.Actor{ID: botAccount}}}
	}
	if generation != 0 {
		origin := filing.IssueOrigin{Key: "90/part", FilingOrigin: issues.FilingOrigin{Generation: generation}}
		row, err := f.store.Get(t.Context(), f.key)
		if err != nil {
			t.Fatal(err)
		}
		var item itemRecord
		if err := json.Unmarshal(row.Data, &item); err != nil {
			t.Fatal(err)
		}
		item.FilingOrigin = &origin
		if err := f.saveItemProgress(t.Context(), f.key, &row, item); err != nil {
			t.Fatal(err)
		}
	}
	gh := &triageGitHub{
		fakeRepository: f.repo,
		blockers:       make(map[int][]int),
		issueSnapshots: map[int]github.Issue{closedIssue: {Number: closedIssue, State: "CLOSED"}},
		missing:        make(map[int]bool),
	}
	f.issues, f.reconciler.repo = gh, gh
	report := namedStopReport(t, author)
	report.Result.Session = "named-stop-session"
	f.sync(report)
	f.pass()
	return triageFixture{fixture: f, gh: gh}, holds, author
}

func (f triageFixture) closePrerequisite(number int) {
	f.gh.issueSnapshots[number] = github.Issue{Number: number, State: "CLOSED"}
}

func (f triageFixture) requirePrerequisiteLinks(want ...int) {
	f.t.Helper()
	if got := f.gh.blockers[issueNumber]; !slices.Equal(got, want) || len(f.gh.writes) != len(want) {
		f.t.Fatalf("linked blockers = %v with writes %v, want %v", got, f.gh.writes, want)
	}
}

// Rejects checking triage allowances before named links and stalling after
// closure when a stopped author already has a pull request.
func TestWorkItemLinksNamedPrerequisitesAtBound(t *testing.T) {
	for _, withPR := range []bool{false, true} {
		t.Run(fmt.Sprintf("open PR %t", withPR), func(t *testing.T) {
			f, holds, author := prerequisiteFixture(t, withPR, issues.MaxFilingGeneration, true)
			f.pass()
			f.pass()
			f.noGrant()
			f.requirePrerequisiteLinks(successor, secondBlocker)
			f.publishExistingWait(true)
			f.pass()
			f.pass()
			_, item := f.phase(WaitBlockers)
			f.noGrant()
			f.requireAttempts(4)
			if len(item.TriageDecisions) != 1 || len(holds.comments) != 0 {
				t.Fatalf("linking fell back to triage or a hold: %+v, %v", item.TriageDecisions, holds.comments)
			}
			f.closePrerequisite(successor)
			f.closePrerequisite(secondBlocker)
			f.publishExistingWait(false)
			f.pass()
			f.grant(implementer, author.Generation+1)
		})
	}
}

// Rejects validating links one at a time, dropping the refusal from fallback,
// and retrying a refused round on every pass after its endpoint changes.
func TestWorkItemRefusesWholeNamedPrerequisiteSet(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		arrange      func(*triageGitHub)
	}{
		{"missing", "Dependency endpoint #54 is missing.", func(gh *triageGitHub) { gh.missing[secondBlocker] = true }},
		{"cycle", "would create a dependency cycle", func(gh *triageGitHub) { gh.blockers[secondBlocker] = []int{issueNumber} }},
		{
			"capacity",
			"#7 cannot be recorded as blocked by #54. It has 100 blockers",
			func(gh *triageGitHub) {
				issue := github.Issue{Number: issueNumber, State: "OPEN"}
				for i := range 99 {
					issue.BlockedBy = append(issue.BlockedBy, issues.IssueRef{Number: i + 100, Repository: "o/r"})
				}
				gh.issueSnapshots[issueNumber] = issue
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, author := prerequisiteFixture(t, false, 0, false)
			tc.arrange(f.gh)
			f.pass()
			f.noGrant()
			f.requirePrerequisiteLinks()
			delete(f.gh.missing, secondBlocker)
			delete(f.gh.blockers, secondBlocker)
			delete(f.gh.issueSnapshots, issueNumber)
			f.pass()
			f.pass()
			grant := f.grant(triager, author.Generation+1)
			f.requirePrerequisiteLinks()
			for _, want := range []string{namedStop, "The fixture cannot run.", "### Issue\n\n#52", tc.reason} {
				if !strings.Contains(grant.Brief, want) {
					t.Errorf("triage brief missing %q:\n%s", want, grant.Brief)
				}
			}
			f.reportTriage(grant, retryDecision)
			f.pass()
			f.grant(implementer, grant.Generation+1)
			f.requirePrerequisiteLinks()
		})
	}
}

// Rejects replacing the staged set or waiting on the first link before the
// remaining link can be written after a restart.
func TestWorkItemRestartsNamedPrerequisiteLinks(t *testing.T) {
	for _, cut := range []int{1, 2} {
		t.Run(fmt.Sprintf("after write %d", cut), func(t *testing.T) {
			f, _, _ := prerequisiteFixture(t, false, 0, false)
			f.pass()
			_, staged := f.phase(ToTriage)
			if staged.Prerequisites == nil || len(staged.Prerequisites.Transfers) != 2 || staged.Prerequisites.Linked {
				t.Fatalf("staged round = %+v", staged.Prerequisites)
			}
			f.gh.interruptAt = cut
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.gh.cancel = cancel
			if _, _, err := f.step(ctx, f.key); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted link returned %v", err)
			}
			if len(f.gh.writes) != cut {
				t.Fatalf("interrupted writes = %v, want %d", f.gh.writes, cut)
			}
			f.publishExistingWait(true)
			f.restart()
			f.issues, f.reconciler.repo = f.gh, f.gh
			f.pass()
			f.pass()
			f.phase(WaitBlockers)
			f.requirePrerequisiteLinks(successor, secondBlocker)
			// Scope has published the wait, but its graph still lacks the links.
			body := statusComment(t, f.repo).Body
			for _, want := range []string{"- #52 ", "- #54 ", namedStop} {
				if !strings.Contains(body, want) {
					t.Errorf("status missing %q after restart:\n%s", want, body)
				}
			}
			f.noGrant()
		})
	}
}

// Rejects resuming a released stop before rechecking its names, and raising
// another hold or losing the refusal when the released stop resumes on a PR.
func TestWorkItemLinksNamedPrerequisitesAfterRelease(t *testing.T) {
	for _, outcome := range []string{"open", "closed", "refused"} {
		t.Run(outcome, func(t *testing.T) {
			f, holds, author := prerequisiteFixture(t, true, issues.MaxFilingGeneration, false)
			f.gh.missing[secondBlocker] = true
			f.pass()
			f.pass()
			final := f.grant(triager, author.Generation+1)
			f.requireFinalOffer(final, 0, finalActions, "Dependency endpoint #54 is missing.")
			f.endTriageFailed(final)
			for range 8 {
				f.pass()
				f.noGrant()
			}
			f.requirePrerequisiteLinks()
			f.requireStopHold(holds, namedStop, "filing generation 2/2", "Dependency endpoint #54 is missing.")
			switch outcome {
			case "open":
				delete(f.gh.missing, secondBlocker)
			case "closed":
				delete(f.gh.missing, secondBlocker)
				f.closePrerequisite(successor)
				f.closePrerequisite(secondBlocker)
			}
			holds.labels = nil
			f.now = time.Now().Add(time.Minute)
			for range 4 {
				f.pass()
			}
			if outcome == "open" {
				f.requirePrerequisiteLinks(successor, secondBlocker)
				f.publishExistingWait(true)
				f.pass()
				f.pass()
				f.phase(WaitBlockers)
				f.noGrant()
				return
			}
			f.requirePrerequisiteLinks()
			grant := f.grant(implementer, final.Generation+1)
			if outcome == "refused" && !strings.Contains(grant.Brief, "Dependency endpoint #54 is missing.") {
				t.Fatalf("resumed brief lost refusal:\n%s", grant.Brief)
			}
			if outcome == "refused" && !strings.Contains(grant.ResumeBrief, "Dependency endpoint #54 is missing.") {
				t.Fatalf("session continuation lost refusal:\n%s", grant.ResumeBrief)
			}
			if len(holds.comments) != 1 || len(holds.labels) != 0 {
				t.Fatalf("released stop raised another hold: %v, %v", holds.comments, holds.labels)
			}
		})
	}
}

// Rejects treating an unavailable endpoint as a permanently invalid one.
func TestWorkItemRetriesNamedPrerequisiteRead(t *testing.T) {
	f, holds, _ := prerequisiteFixture(t, false, 0, false)
	unavailable := errors.New("dependency read temporarily unavailable")
	f.gh.issueErrors = map[int]error{secondBlocker: unavailable}
	if _, _, err := f.step(t.Context(), f.key); !errors.Is(err, unavailable) {
		t.Fatalf("unavailable read returned %v", err)
	}
	_, item := f.phase(ToTriage)
	if item.Prerequisites != nil || len(holds.comments) != 0 {
		t.Fatalf("transient read changed routing: %+v, %v", item.Prerequisites, holds.comments)
	}
	f.noGrant()
	f.requirePrerequisiteLinks()
	delete(f.gh.issueErrors, secondBlocker)
	f.pass()
	f.pass()
	f.requirePrerequisiteLinks(successor, secondBlocker)
}

// Rejects writing any link while another named endpoint is held.
func TestWorkItemPausesNamedPrerequisitesForEndpointHold(t *testing.T) {
	f, _, _ := prerequisiteFixture(t, false, 0, false)
	f.pass()
	f.gh.issueSnapshots[secondBlocker] = github.Issue{
		Number: secondBlocker,
		State:  "OPEN",
		Labels: map[string]github.Attribution{issues.ActionNeededLabel: {}},
	}
	f.pass()
	f.phase(ToTriage)
	f.noGrant()
	f.requirePrerequisiteLinks()
	delete(f.gh.issueSnapshots, secondBlocker)
	f.pass()
	f.requirePrerequisiteLinks(successor, secondBlocker)
}

// Rejects linking to an endpoint that closed since the round was staged.
func TestWorkItemSkipsClosedNamedPrerequisiteOnReplay(t *testing.T) {
	f, _, author := prerequisiteFixture(t, false, 0, false)
	f.pass()
	f.closePrerequisite(successor)
	f.pass()
	f.requirePrerequisiteLinks(secondBlocker)
	f.closePrerequisite(secondBlocker)
	f.pass()
	f.pass()
	f.grant(implementer, author.Generation+1)
}

// Rejects falling back to triage before a partially applied wait has settled,
// including when Scope has not observed the successful link yet.
func TestWorkItemWaitsAfterPartialNamedPrerequisiteRefusal(t *testing.T) {
	f, _, author := prerequisiteFixture(t, false, 0, false)
	f.gh.linkErrors = map[int]error{secondBlocker: &github.StatusError{Status: http.StatusUnprocessableEntity}}
	f.pass()
	f.pass()
	f.pass()
	f.phase(WaitBlockers)
	f.noGrant()
	f.closePrerequisite(successor)
	f.pass()
	grant := f.grant(triager, author.Generation+1)
	if !strings.Contains(grant.Brief, "GitHub refused the dependency of #7 on #54") {
		t.Fatalf("triage brief lost the refusal:\n%s", grant.Brief)
	}
	if !slices.Equal(f.gh.writes, []string{"add", "refused add"}) || !slices.Equal(f.gh.blockers[issueNumber], []int{successor}) {
		t.Fatalf("partial wait lost or repeated: %v, writes %v", f.gh.blockers[issueNumber], f.gh.writes)
	}
}
