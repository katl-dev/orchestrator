package workitem

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/queue"
	"github.com/katl-dev/orchestrator/review"
)

// spikeLabel is not the label name a hard-coded check would look for.
const spikeLabel = "kind/question"

const (
	spikeFollowUp = `{"key":"fix-it","kind":"task","title":"Fix it","body":"Fix it.\n\n**Done when:** it works.","blocks":[12],"after":[]}`
	spikeTitle    = "Report on the question"
	spikeSummary  = "Answer the question."
)

func spikeResult(followups ...string) string {
	return fmt.Sprintf(`{"status":"done","answer":"answered","report":"docs/spikes/7-question.md","summary":%q,"commit":{"subject":%q,"body":"The spike asks a question."},"followups":[%s],"need":null}`,
		spikeSummary, spikeTitle, strings.Join(followups, ","))
}

// setupSpike configures a spike label other than "spike" and labels the
// WorkItem's issue with it.
func setupSpike(t *testing.T) *fixture {
	t.Helper()
	agents := fixtureAgents(false)
	agents.Roles[investigator] = []agent.Profile{{Harness: "fixture", Model: "write", Effort: "medium"}}
	f := setupWithAgents(t, agents)
	cfg := strings.Replace(fixtureTarget, `spike = ["spike"]`, fmt.Sprintf("spike = [%q]", spikeLabel), 1)
	if err := f.store.RecordTarget([]byte(cfg), defaultHead); err != nil {
		t.Fatal(err)
	}
	f.repo.liveLabels = map[string]github.Attribution{spikeLabel: {}}
	return f
}

func TestWorkItemGrantsSpikeToInvestigator(t *testing.T) {
	marker := issues.Marker(issues.ToolPrefix, filing.OriginKind, "3/question")
	for _, tc := range []struct {
		name        string
		author      int64
		body        string
		filedByLoop bool
	}{
		{"filed by the loop", botAccount, "The question.\n\n" + marker, true},
		{"marker from another author", 7, "The question.\n\n" + marker, false},
		{"App author without a marker", botAccount, "The question.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupSpike(t)
			cfg := strings.ReplaceAll(fixtureTarget, `spike = ["spike"]`, fmt.Sprintf("spike = [%q]", spikeLabel))
			cfg = strings.ReplaceAll(cfg, "Done when", "Acceptance criteria")
			if err := f.store.RecordTarget([]byte(cfg), defaultHead); err != nil {
				t.Fatal(err)
			}
			f.repo.issueAuthor, f.repo.issueBody = github.Actor{ID: tc.author}, tc.body
			blockedBySpike := func(repository string) []github.IssueRef {
				return []github.IssueRef{{Number: issueNumber, Repository: repository}}
			}
			f.repo.openIssues = []github.Issue{
				{Number: 21, State: "OPEN", BlockedBy: blockedBySpike("O/R")},
				{Number: 20, State: "OPEN", BlockedBy: blockedBySpike("o/r")},
				{Number: 22, State: "OPEN", BlockedBy: blockedBySpike("other/r")},
				{Number: 23, State: "OPEN"},
			}
			client := materialClientWithIssues(t, map[int]string{
				20: `{"number":20,"state":"OPEN","title":"First dependant","body":"Wait.","issueFieldValues":{"nodes":[]},"author":{"__typename":"User","databaseId":7}}`,
				21: `{"number":21,"state":"OPEN","title":"Outsider title","body":"Wait.","issueFieldValues":{"nodes":[]},"author":{"__typename":"User","databaseId":8}}`,
			})
			f.material = admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7})
			f.pass()
			f.phase(ToPlan)
			grant := f.grant(investigator, 1)
			filingFact := "The control loop did not file this spike. Follow-ups may be tasks, designs or spikes."
			if tc.filedByLoop {
				filingFact = "The control loop filed this spike. Follow-ups may be tasks or designs only."
			}
			for _, want := range []string{
				"## Open dependants\n\n- #20 First dependant\n- #21 (title withheld)\n",
				"Required section: Acceptance criteria",
				filingFact,
			} {
				if !strings.Contains(grant.Brief, want) {
					t.Errorf("brief does not include %q:\n%s", want, grant.Brief)
				}
			}
			for _, absent := range []string{"Outsider title", "#22", "#23"} {
				if strings.Contains(grant.Brief, absent) {
					t.Errorf("brief includes %q", absent)
				}
			}
			record, err := f.store.Attempt(t.Context(), grant.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := []controlplane.SpikeDependant{{Number: 20, Title: "First dependant"}, {Number: 21}}
			if !slices.Equal(record.SpikeDependants, want) || record.SpikeFiledByLoop != tc.filedByLoop {
				t.Fatalf("stored snapshot = %+v, filed by loop %t; want %+v, %t", record.SpikeDependants, record.SpikeFiledByLoop, want, tc.filedByLoop)
			}
			if !record.WritesBranch || record.Branch != Branch(issueNumber) {
				t.Fatalf("investigator grant does not write the WorkItem branch: %+v", record.Grant)
			}
			got := grant.ResultContext
			if got == nil || !slices.Equal(got.SpikeDependants, []int{20, 21}) || got.SpikeFiledByLoop != tc.filedByLoop || got.RequiredSection != "Acceptance criteria" {
				t.Fatalf("lease result context = %+v", got)
			}
		})
	}
}

func TestWorkItemValidatesInvestigatorResultAgainstGrant(t *testing.T) {
	for _, tc := range []struct {
		name, followup string
	}{
		{"dependant outside the snapshot", strings.Replace(spikeFollowUp, `"blocks":[12]`, `"blocks":[13]`, 1)},
		{"spike from a loop-filed spike", strings.Replace(spikeFollowUp, `"kind":"task"`, `"kind":"spike"`, 1)},
		{"body without the required section", strings.Replace(spikeFollowUp, `\n\n**Done when:** it works.`, ``, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupSpike(t)
			id := f.endGrantedDelivery(controlplane.Grant{
				Role:             investigator,
				SpikeDependants:  []controlplane.SpikeDependant{{Number: 12, Title: "Waits"}},
				SpikeFiledByLoop: true,
			}, spikeResult(tc.followup), controlplane.PushMoved)
			f.pass()
			f.deliveryState(id, measures.StateSettled, measures.OutcomeFailed)
			if f.repo.prCreates != 0 || f.publishedPR() != (queue.Text{}) {
				t.Fatal("published a rejected investigator result")
			}
		})
	}
	t.Run("without a push", func(t *testing.T) {
		f := setupSpike(t)
		attempt, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
			Runner:       "worker",
			Grace:        time.Hour,
			WorkItem:     f.key.ID,
			Role:         investigator,
			WritesBranch: true,
			Branch:       Branch(issueNumber),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, apply, err := f.store.EndAttempt(t.Context(), attempt.ID, *harnessResult(t, spikeResult(spikeFollowUp))); !apply || err != nil {
			t.Fatalf("end attempt = %t, %v", apply, err)
		}
		id := attempt.ID
		f.pass()
		f.deliveryState(id, measures.StateSettled, measures.OutcomeFailed)
	})
	valid := spikeResult(spikeFollowUp)
	for _, tc := range []struct {
		name, result string
	}{
		{"valid", valid},
		{"stored before need", strings.Replace(valid, `,"need":null`, "", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupSpike(t)
			id := f.endGrantedDelivery(controlplane.Grant{
				Role:             investigator,
				SpikeDependants:  []controlplane.SpikeDependant{{Number: 12, Title: "Waits"}},
				SpikeFiledByLoop: true,
			}, tc.result, controlplane.PushMoved)
			f.pass()
			f.deliveryState(id, measures.StateSettled, measures.OutcomeDone)
			attempt, err := f.store.Attempt(t.Context(), id)
			if err != nil || attempt.Settlement != measures.SettlementApplied || string(attempt.Result) != tc.result {
				t.Fatalf("settled attempt = %s with result %s, error %v", attempt.Settlement, attempt.Result, err)
			}
			if f.repo.prCreates != 1 || len(f.repo.prs) != 1 {
				t.Fatalf("pull requests = %+v after %d creates", f.repo.prs, f.repo.prCreates)
			}
			body := fmt.Sprintf("%s\n\nRefs #%d\n\n%s", spikeSummary, issueNumber, issues.Marker(issues.ToolPrefix, pullRequestKind, attemptKey(issueNumber, id)))
			if pr := f.repo.prs[0]; pr.Title != spikeTitle || pr.Body != body {
				t.Fatalf("published PR = %q / %q, want %q / %q", pr.Title, pr.Body, spikeTitle, body)
			}
		})
	}
}

func TestNextRoleKeepsInvestigatorAfterFailures(t *testing.T) {
	failedAs := func(role string) controlplane.AttemptRecord {
		return controlplane.AttemptRecord{
			Grant:      controlplane.Grant{Role: role},
			State:      measures.StateSettled,
			Outcome:    measures.OutcomeFailed,
			Settlement: measures.SettlementApplied,
		}
	}
	twice := []controlplane.AttemptRecord{failedAs(investigator), failedAs(investigator)}
	for _, phase := range []Phase{ToPlan, Ready, ToImplement, ToFix} {
		if got := nextRole(phase, Facts{Spike: true, Attempts: twice}); got != investigator {
			t.Errorf("spike at %s after two failures selected %q, want investigator", phase, got)
		}
	}
	// Without the label the Investigator's failures still count.
	for phase, want := range map[Phase]string{ToPlan: planner, Ready: implementer, ToImplement: implementer, ToFix: implementer} {
		if got := nextRole(phase, Facts{Attempts: twice[:1]}); got != want {
			t.Errorf("task at %s after one investigator failure selected %q, want %q", phase, got, want)
		}
	}
	if got := nextRole(ToImplement, Facts{Attempts: twice}); got != debugger {
		t.Errorf("task after two investigator failures selected %q, want debugger", got)
	}
	if got := nextRole(ToTriage, Facts{Spike: true}); got != "" {
		t.Errorf("spike at triage without a stop selected %q", got)
	}
}

// Reject granting another Investigator attempt after a spike exhausts review rounds.
func TestNextRoleTriagesSpikeAtReviewLimit(t *testing.T) {
	f := Facts{
		Spike:        true,
		PR:           &PRFact{Number: 42, Head: "a"},
		ReviewRounds: 1,
		triageLimit:  2,
		Reviews:      []Review{{Head: "a", Generation: 3, Verdict: review.Changes, Spike: true}},
	}
	phase, _ := Compute(f)
	if got := nextRole(phase, f); got != triager {
		t.Errorf("nextRole(%s) = %q, want %q", phase, got, triager)
	}
}

// Reject leaving a validly shaped split pending when the spike's grant did
// not offer division, even if the issue's kind changes before settlement.
func TestSpikeTriageRefusesUnofferedSplit(t *testing.T) {
	f := setupSpike(t)
	gh := f.setupStopHolds()
	f.pass()
	author := f.grant(investigator, 1)
	f.sync(reportStop(t, author, "prerequisite", ""))
	f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadOID: deliveryHead, Author: github.Actor{ID: botAccount}}}
	f.pass()
	f.pass()
	grant := f.grant(triager, 2)
	if strings.Contains(grant.Brief, "Scope decisions on offer") {
		t.Fatalf("spike brief offered scope decisions: %s", grant.Brief)
	}
	f.repo.liveLabels = nil
	f.restart()
	f.reportTriage(grant, fmt.Sprintf(twoPartSplit, `"close"`))
	for range 7 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	f.requireStopHold(gh, "Triage choice `split` was not offered in the grant.", "ordinary slots used 1/2")
	if f.repo.prs[0].State != "OPEN" {
		t.Fatalf("unoffered decision changed the pull request: %+v", f.repo.prs[0])
	}
}

func TestWorkItemMergedSpikeReportLeavesSpikeOpen(t *testing.T) {
	f := setupSpike(t)
	holds, err := decisions.New(f.store, holdtest.NewGitHub(), nil, decisions.Config{Prefix: "seter"})
	if err != nil {
		t.Fatal(err)
	}
	f.decisions = holds
	f.repo.prs = []github.PR{{Number: 42, State: "MERGED"}}
	f.pass()
	f.pass()
	f.phase(WaitMaintainer)
	f.noGrant()
	if f.repo.closes != 0 || f.repo.state != "OPEN" {
		t.Fatalf("spike state %q after %d closes", f.repo.state, f.repo.closes)
	}
	recorded, err := f.store.StepRecorded(t.Context(), f.key, closeStep(42))
	if err != nil || recorded {
		t.Fatalf("close step recorded = %t, error %v", recorded, err)
	}

	task := setup(t)
	task.repo.prs = []github.PR{{Number: 42, State: "MERGED"}}
	task.pass()
	if task.repo.closes != 1 || task.repo.state != "CLOSED" {
		t.Fatalf("task state %q after %d closes", task.repo.state, task.repo.closes)
	}
}
