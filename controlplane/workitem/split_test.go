package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const splitResult = `{"action":"split","reason":"The part is independent.","guidance":"Plan the remaining fixture.","blocked_by":null,"release_dependants":[81,82],"draft":{"title":"First part","body":"**Done when:** The part works.","workflow":null,"blocked_by":[],"defect":"none","defect_pull_request":null},"mode":"plan","mode_reason":null,"pr_disposition":null,"evidence":null,"statement":null}`

type splitIntake struct {
	creates int
	repo    *fakeRepository
	closed  bool
}

func (s *splitIntake) File(_ context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	if !batch.Distinct || batch.Source != issueNumber || len(batch.Drafts) != 1 || batch.Drafts[0].Key != "split-2" {
		return filing.Result{}, 0, fmt.Errorf("unexpected split batch: %+v", batch)
	}
	if s.creates == 0 {
		s.creates++
		state := "OPEN"
		if s.closed {
			state = "CLOSED"
		}
		s.repo.blockerIssues[80] = github.Issue{Number: 80, State: state}
	}
	return filing.Result{State: filing.Filed, Issues: []int{80}}, 0, nil
}

func (*splitIntake) Workflows(context.Context, int) (filing.IssueWorkflows, error) {
	return filing.IssueWorkflows{}, nil
}

var errInterruptedSplit = errors.New("interrupted after write")

// This fake loses the read-back after each native mutation once. Restarting
// must find the effect before attempting it again.
type splitGitHub struct {
	*fakeRepository
	interrupt                            bool
	replaceAfterClose                    bool
	loseRead                             bool
	bodyWrites, removes, closes, deletes int
}

func (g *splitGitHub) after(err error) error {
	if err == nil && g.interrupt {
		g.loseRead = true
	}
	return err
}

func (g *splitGitHub) RefreshIssue(ctx context.Context, n int) (github.Issue, error) {
	if g.loseRead {
		g.loseRead = false
		return github.Issue{}, errInterruptedSplit
	}
	return g.fakeRepository.RefreshIssue(ctx, n)
}

func (g *splitGitHub) RefreshPR(ctx context.Context, n int) (github.PR, error) {
	if g.loseRead {
		g.loseRead = false
		return github.PR{}, errInterruptedSplit
	}
	return g.fakeRepository.RefreshPR(ctx, n)
}

func (g *splitGitHub) BranchHead(ctx context.Context, branch string) (string, error) {
	if g.loseRead {
		g.loseRead = false
		return "", errInterruptedSplit
	}
	return g.fakeRepository.BranchHead(ctx, branch)
}

func (g *splitGitHub) SetIssueBody(ctx context.Context, n int, body string) error {
	g.bodyWrites++
	return g.after(g.fakeRepository.SetIssueBody(ctx, n, body))
}

func (g *splitGitHub) AddBlockedBy(ctx context.Context, n, blocker int) error {
	return g.after(g.fakeRepository.AddBlockedBy(ctx, n, blocker))
}

func (g *splitGitHub) RemoveBlockedBy(ctx context.Context, n, blocker int) error {
	if n == 82 {
		return errors.New("acceptance task released")
	}
	found := false
	for _, ref := range g.blockerIssues[n].BlockedBy {
		found = found || ref.Number == 80
	}
	if !found {
		return errors.New("dependant released before replacement link")
	}
	g.removes++
	return g.after(g.fakeRepository.RemoveBlockedBy(ctx, n, blocker))
}

func (g *splitGitHub) ClosePullRequest(ctx context.Context, n int) error {
	g.closes++
	err := g.fakeRepository.ClosePullRequest(ctx, n)
	if g.replaceAfterClose {
		g.branch = "replacement"
	}
	return g.after(err)
}

func (g *splitGitHub) DeleteBranch(ctx context.Context, branch, head string) error {
	g.deletes++
	return g.after(g.fakeRepository.DeleteBranch(ctx, branch, head))
}

func (g *splitGitHub) Issue(ctx context.Context, n int) (github.Issue, error) {
	if issue, ok := g.blockerIssues[n]; ok {
		return issue, nil
	}
	return g.fakeRepository.Issue(ctx, n)
}

// Rejects recording only an open part, dropping a dependant before linking it,
// losing the source's controller metadata, or replaying a completed mutation.
func TestWorkItemAppliesSplit(t *testing.T) {
	for _, tc := range []struct {
		name, disposition, refusal                     string
		closed, cut, cycle, changed, replacementBranch bool
	}{
		{name: "open", cut: true},
		{name: "already closed", closed: true, cut: true},
		{name: "keep", disposition: "keep", cut: true},
		{name: "close", disposition: "close", cut: true},
		{name: "changed head", disposition: "close", changed: true, refusal: "head changed"},
		{name: "replacement ref", disposition: "close", replacementBranch: true, refusal: "different head"},
		{name: "cycle", cycle: true, refusal: "dependency cycle"},
		{name: "incomplete", refusal: "complete replacement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			holds := f.setupStopHolds()
			ctx := t.Context()
			origin := issues.Marker(issues.ToolPrefix, "origin", "2/first")
			original := "Original scope\n\n**Accepts:** #20\n\n" + origin
			f.repo.blockerIssues = map[int]github.Issue{
				issueNumber: {Number: issueNumber, State: "OPEN", Body: original},
				81:          {Number: 81, State: "OPEN", BlockedBy: []github.IssueRef{{Number: issueNumber, Repository: "o/r"}}},
				82:          {Number: 82, State: "OPEN", Body: "**Accepts:** #20", BlockedBy: []github.IssueRef{{Number: issueNumber, Repository: "o/r"}}},
			}
			g := &splitGitHub{fakeRepository: f.repo, interrupt: tc.cut, replaceAfterClose: tc.replacementBranch}
			intake := &splitIntake{repo: f.repo, closed: tc.closed}
			restart := func() {
				f.restart()
				f.repo = g.fakeRepository
				f.reconciler.repo, f.issues, f.filer = g, g, intake
				f.reconciler.now = func() time.Time { return f.now }
			}
			restart()
			f.pass()
			a := f.grant(planner, 1)
			f.sync(reportStop(t, a, "prerequisite", ""))
			f.pass()
			if tc.disposition != "" {
				f.repo.prs = []github.PR{{Number: 42, State: "OPEN", HeadRef: Branch(issueNumber), HeadOID: "head", Author: github.Actor{ID: botAccount}}}
				f.repo.branch = "head"
			}
			f.pass()
			triage := f.grant(triager, 2)
			replacement := replacementText
			if tc.name == "incomplete" {
				replacement = "Scope without acceptance criteria."
			}
			result := splitResult
			if tc.disposition != "" {
				result = strings.Replace(result, `"pr_disposition":null`, `"pr_disposition":"`+tc.disposition+`"`, 1)
			}
			if tc.cycle {
				result = strings.Replace(result, `"blocked_by":[]`, `"blocked_by":[7]`, 1)
			}
			if _, err := f.leases.RecordRoundFiles(ctx, "worker", triage.ID, triage.Generation, 1, map[string][]byte{"replacement.md": []byte(replacement)}); err != nil {
				t.Fatal(err)
			}
			f.sync(controlplane.AttemptReport{ID: triage.ID, Generation: triage.Generation, Result: harnessResult(t, result)})
			if tc.changed {
				f.repo.prs[0].HeadOID = "other"
			}
			if tc.name == "close" {
				f.repo.createCommentErr = errors.New("lost closure comment response")
				f.repo.landCommentOnError = true
			}
			for range 45 {
				_, err := f.reconcile(ctx, f.key)
				if err != nil && !errors.Is(err, errInterruptedSplit) {
					t.Fatal(err)
				}
				f.now = f.now.Add(time.Minute)
				restart()
			}
			row, err := f.store.Get(ctx, f.key)
			if err != nil {
				t.Fatal(err)
			}
			var item itemRecord
			if err := json.Unmarshal(row.Data, &item); err != nil {
				t.Fatal(err)
			}
			d := item.latestSplit()
			if d == nil {
				t.Fatalf("no split recorded: %+v", item)
			}
			if tc.refusal != "" {
				if d.Split.Completed || !strings.Contains(d.Split.Refusal, tc.refusal) || row.Phase != string(WaitMaintainer) || len(holds.labels) == 0 {
					t.Fatalf("refused split: %+v, phase %s, labels %v", d.Split, row.Phase, holds.labels)
				}
				if (tc.name == "incomplete" || tc.changed) && (intake.creates != 0 || g.bodyWrites != 0 || g.blockWrites != 0) {
					t.Fatal("invalid split performed writes before validation")
				}
				if tc.replacementBranch && (g.branch != "replacement" || g.deletes != 0) {
					t.Fatal("replacement branch was deleted")
				}
				return
			}
			if !d.Split.Completed || d.Split.Part != 80 || intake.creates != 1 || g.removes != 1 || g.blockWrites != 2 || g.bodyWrites != 3 {
				t.Fatalf("split = %+v, creates %d, links %d, removes %d, body writes %d", d.Split, intake.creates, g.blockWrites, g.removes, g.bodyWrites)
			}
			recorded, err := f.store.StepRecorded(ctx, f.key, "split-complete:2")
			if err != nil || !recorded {
				t.Fatalf("completion checkpoint missing: %v", err)
			}
			source := g.blockerIssues[issueNumber]
			if source.Body != strings.TrimSpace(replacementText)+"\n\n**Accepts:** #20\n\n"+origin {
				t.Fatalf("body = %q", source.Body)
			}
			if !f.hasBlocker(source, 80) || !f.hasBlocker(g.blockerIssues[82], issueNumber) || !f.hasBlocker(g.blockerIssues[81], 80) || f.hasBlocker(g.blockerIssues[81], issueNumber) {
				t.Fatal("incorrect dependency links")
			}
			if tc.disposition == "close" && (g.prs[0].State != "CLOSED" || g.branch != "" || g.closes != 1 || g.deletes != 1 ||
				len(g.prComments[42]) != 1 || !strings.Contains(g.prComments[42][0].Body, "The part is independent.")) {
				t.Fatal("PR closure or branch deletion not performed exactly once")
			}
			if tc.disposition == "keep" && (g.prs[0].State != "OPEN" || g.branch != "head") {
				t.Fatal("kept PR changed")
			}
			if !tc.closed {
				f.phase(WaitBlockers)
				f.noGrant()
				part := g.blockerIssues[80]
				part.State = "CLOSED"
				g.blockerIssues[80] = part
			}
			f.pass()
			f.phase(ToPlan)
			f.grant(planner, 3)
		})
	}
}
