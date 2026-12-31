package control

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// scriptedReviewer returns the next scripted result on each run and reports a
// session it can resume. The session's usage is cumulative, 3 tokens after the
// first run and 5 after the second.
type scriptedReviewer struct {
	results    []string
	usage      [][]agent.Usage
	scripts    []string // optional commands run in the attempt checkout
	unfinished []int    // streams that report usage and any result before their script blocks, with no end event
	reported   []int    // completed streams whose child has not exited yet

	mu    sync.Mutex
	specs []agent.Spec
}

func (*scriptedReviewer) Name() string                     { return "two" }
func (*scriptedReviewer) Capabilities() agent.Capabilities { return agent.Capabilities{Resume: true} }

func (h *scriptedReviewer) Prepare(spec agent.Spec) (agent.Launch, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.specs = append(h.specs, spec)
	if len(h.specs) > len(h.results) {
		return agent.Launch{}, fmt.Errorf("run %d is not scripted", len(h.specs))
	}
	i := len(h.specs) - 1
	report := fmt.Sprintf("printf '%%d\\n' %d", i)
	if i < len(h.scripts) && h.scripts[i] != "" {
		script := h.scripts[i] + "\n" + report
		if slices.Contains(h.unfinished, i) || slices.Contains(h.reported, i) {
			script = report + "\n" + h.scripts[i]
		}
		return agent.Launch{Argv: []string{"bash", "-ec", script}}, nil
	}
	return agent.Launch{Argv: []string{"printf", "%d", fmt.Sprint(i)}}, nil
}

func (h *scriptedReviewer) Decode(stream io.Reader, emit func(agent.Event) error) error {
	out, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	var run int
	if _, err := fmt.Sscan(string(out), &run); err != nil {
		return fmt.Errorf("fake run did not report its number: %q", out)
	}
	if err := emit(agent.Event{Kind: agent.EventSession, Session: "s1"}); err != nil {
		return err
	}
	usage := []agent.Usage{{Input: int64(3 + 2*run)}}
	if h.usage != nil {
		usage = h.usage[run]
	}
	for _, u := range usage {
		if err := emit(agent.Event{Kind: agent.EventUsage, Usage: u}); err != nil {
			return err
		}
	}
	unfinished := slices.Contains(h.unfinished, run)
	if !unfinished || h.results[run] != "" {
		if err := emit(agent.Event{Kind: agent.EventResult, Result: []byte(h.results[run])}); err != nil {
			return err
		}
	}
	if unfinished {
		return nil
	}
	return emit(agent.Event{Kind: agent.EventEnd})
}

// reviewFixture prepares a pull request on branch kindling/issue-7 whose head
// is returned, with the scripted reviewer configured. With earlier set, the head
// changes only line 5 of a.go. The pull request holds a review of the previous
// commit with the supplied findings, defaulting to a nit and a blocker at a.go:2.
func reviewFixture(t *testing.T, h *scriptedReviewer, earlier bool, earlierProfile string, findings ...issue.Finding) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "m", Family: "x", Price: agent.Price{Input: 1e6}}}
	f.fakeDelivery(h)

	r := f.repo
	r.Commit("main", map[string]string{"kindling/main.go": "package main\n"}, "kindling")
	lines := func(five string) string {
		var b strings.Builder
		for i := 1; i <= 10; i++ {
			text := fmt.Sprintf("line %d", i)
			if i == 5 {
				text = five
			}
			b.WriteString(text + "\n")
		}
		return b.String()
	}
	reviewed := r.Commit("kindling/issue-7", map[string]string{"a.go": lines("line 5")}, "first")
	head := reviewed
	if earlier {
		head = r.Commit("kindling/issue-7", map[string]string{"a.go": lines("line five")}, "second")
	}
	f.edit(func(st *githubtest.State) {
		pr := githubtest.OpenPR(head, true)
		pr.Head.Ref = "kindling/issue-7"
		st.PR = pr
		st.Message = "Change it\n\nKindling-Refs: #7\n"
	})
	if earlier {
		if len(findings) == 0 {
			findings = []issue.Finding{jobstest.NitAt("a.go", 1), jobstest.BlockingAt("a.go", 2, issue.GroundRule, 0)}
		}
		f.seedReview(issue.Review{
			Head:     reviewed,
			Verdict:  ledger.OutcomeChanges,
			Profile:  earlierProfile,
			Findings: findings,
		})
	}
	return f, head
}

func (f *fixture) runReview() error {
	f.t.Helper()
	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		f.t.Fatal(err)
	}
	return runReviewJob(f.s, ctx, jobOf(o), o, "two/c/low", "two/c/low")
}

// Replacing an interrupted repair session must supply the original review
// brief and refused findings as well as the instructions for repairing them.
func TestInterruptedReviewRepairRestartsWithItsFindings(t *testing.T) {
	repaired := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("a.go", 3, issue.GroundRegression, 0))
	invalid := strings.Replace(repaired, `"trigger":"ordinary"`, `"trigger":null`, 1)
	repairStarted := filepath.Join(t.TempDir(), "repair-started")
	h := &scriptedReviewer{
		results: []string{invalid, repaired, repaired, jobstest.ConfirmReview(repaired)},
		scripts: []string{
			"",
			fmt.Sprintf(`touch %q
while :; do sleep 0.05; done`, repairStarted),
		},
	}
	f, _ := reviewFixture(t, h, false, "")
	s := f.s
	s.setSlots(1)
	s.rankBy(map[int]backlog.Key{8: {Number: 8, Priority: backlog.P0}})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(func() { cancel(); s.inflight.Wait() })
	o, err := s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.start(ctx, o, decide.Action{Kind: decide.ActReview}, "review", func(ctx context.Context, j *attempt.Job) error {
		return runReviewJob(s, ctx, j, o, "two/c/low", "two/c/low")
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "resumed repair child", func() bool {
		_, err := os.Stat(repairStarted)
		return err == nil
	})
	urgent := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 8}}}}
	releaseP0 := make(chan struct{})
	runP0 := func(ctx context.Context, _ *attempt.Job) error {
		select {
		case <-releaseP0:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := s.start(ctx, urgent, decide.Action{Kind: decide.ActImplement}, "implement", runP0); err != nil {
		t.Fatal(err)
	}
	// Let the reviewer claim while issue 8 is still queued. The claim offers
	// the free slot to the waiting p0. After dequeueing, that offer would add
	// another entry, and this fixture has no reconcile loop to clear it so
	// the reviewer can get the slot.
	eventually(t, "interrupted reviewer to request its slot", func() bool {
		return s.claimCount() == 1
	})
	if n := nextPriorityIssue(t, ctx, s); n != 8 {
		t.Fatalf("next issue = %d, want 8", n)
	}
	if err := s.start(ctx, urgent, decide.Action{Kind: decide.ActImplement}, "implement", runP0); err != nil {
		t.Fatal(err)
	}
	s.sched.Done(8)
	close(releaseP0)
	s.inflight.Wait()

	if len(h.specs) != 4 {
		t.Fatalf("got %d launches, want initial review, resumed repair, fresh continuation and checker", len(h.specs))
	}
	if h.specs[1].Resume != "s1" || h.specs[2].Resume != "" {
		t.Errorf("repair resumed %q and continuation resumed %q, want s1 and a fresh session", h.specs[1].Resume, h.specs[2].Resume)
	}
	for _, want := range []string{h.specs[0].Brief, invalid, "findings[0].trigger"} {
		if !strings.Contains(h.specs[2].Brief, want) {
			t.Errorf("fresh repair is missing %q: %s", want, h.specs[2].Brief)
		}
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || len(reviews[0].Findings) != 1 || reviews[0].Findings[0].Ground != issue.GroundRegression {
		t.Errorf("posted reviews %+v, want one with the repaired finding", reviews)
	}
}

// Reject using the finder's origin, capping on origin alone, ignoring carries,
// or treating every line in a file that main changed as having the same origin.
func TestLaterRoundAfterRebaseUsesOwnAddedLines(t *testing.T) {
	for _, tc := range []struct {
		name            string
		path            string
		line, carries   int
		finder, checker reviewpolicy.Origin
		capped          bool
	}{
		{"main added an untouched file's line", "b.txt", 1, 0, reviewpolicy.Change, reviewpolicy.Main, true},
		{"the change breaks main's new line", "b.txt", 1, 0, reviewpolicy.Main, reviewpolicy.Change, false},
		{"main's new line carries a block", "b.txt", 1, 1, reviewpolicy.Change, reviewpolicy.Main, false},
		{"the later fix adds a line", "a.go", 5, 0, reviewpolicy.Change, reviewpolicy.Main, false},
		{"the conflict resolution adds a line", "a.txt", 1, 0, reviewpolicy.Change, reviewpolicy.Main, false},
		{"main adds a line away from the conflict", "a.txt", 12, 0, reviewpolicy.Change, reviewpolicy.Main, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finding := jobstest.BlockingAt(tc.path, tc.line, issue.GroundDoneWhen, tc.carries)
			raw := jobstest.ReviewResultJSON(ledger.OutcomeChanges, finding)
			if tc.finder == reviewpolicy.Main {
				raw = strings.Replace(raw, `"origin":"change"`, `"origin":"main"`, 1)
			}
			checks := jobstest.ReviewChecks(raw)
			if checks[0].Origin != tc.finder {
				t.Fatalf("finder reports origin %q, want %q", checks[0].Origin, tc.finder)
			}
			checks[0].Origin = tc.checker
			h := &scriptedReviewer{results: []string{jobstest.ReviewResultJSON(ledger.OutcomeApprove), raw, jobstest.CheckResultJSON(checks...)}}
			f, _ := reviewFixture(t, h, false, "")
			r, branch := f.repo, issue.BranchName(7)
			middle := strings.Repeat("middle\n", 10)
			r.Commit("main", map[string]string{"a.txt": "base first\n" + middle + "base last\n"}, "prepare two separate hunks")
			// Base the pull request's edit on the version with both hunks.
			r.Run(r.Origin, "checkout", "-q", branch)
			r.Run(r.Origin, "rebase", "-q", "main")
			r.Run(r.Origin, "checkout", "-q", "main")
			earlier := r.Commit(branch, map[string]string{"a.txt": "branch first\n" + middle + "base last\n"}, "change the first line")
			f.edit(func(st *githubtest.State) { st.PR.Head.SHA = earlier })
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			if reviews := f.postedReviews(); len(reviews) != 1 || reviews[0].Head != earlier || reviews[0].Verdict != ledger.OutcomeApprove {
				t.Fatalf("first review = %+v, want approval of %s", reviews, earlier)
			}
			if tc.carries != 0 {
				prior := jobstest.BlockingAt(tc.path, tc.line, issue.GroundDoneWhen, 0)
				prior.Disposition = reviewpolicy.Block
				f.seedReview(issue.Review{Head: earlier, Verdict: ledger.OutcomeChanges, Profile: "two/c/low", Findings: []issue.Finding{prior}})
			}

			r.Commit("main", map[string]string{
				"a.txt": "main first\n" + middle + "main last\n",
				"b.txt": "new line on main\nb\n",
			}, "move main")
			r.Run(r.Origin, "checkout", "-q", branch)
			out, err := exec.Command("git", "-C", r.Origin, "rebase", "main").CombinedOutput()
			if err == nil || r.Run(r.Origin, "diff", "--name-only", "--diff-filter=U") != "a.txt" {
				t.Fatalf("rebase = %v, want a conflict in a.txt\n%s", err, out)
			}
			if err := os.WriteFile(filepath.Join(r.Origin, "a.txt"), []byte("resolved first\n"+middle+"main last\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			r.Run(r.Origin, "add", "a.txt")
			r.Run(r.Origin, "-c", "core.editor=true", "rebase", "--continue")
			r.Run(r.Origin, "checkout", "-q", "main")
			lines := r.Run(r.Origin, "show", branch+":a.go") + "\n"
			head := r.Commit(branch, map[string]string{"a.go": strings.Replace(lines, "\nline 5\n", "\nline five\n", 1)}, "later fix")
			f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}

			wantVerdict, wantDisposition := ledger.OutcomeChanges, reviewpolicy.Block
			if tc.capped {
				wantVerdict, wantDisposition = ledger.OutcomeApprove, reviewpolicy.FollowUp
			}
			reviews := f.postedReviews()
			got := reviews[len(reviews)-1]
			if got.Head != head || got.Verdict != wantVerdict || len(got.Findings) != 1 {
				t.Fatalf("later review = %+v, want %s of %s with one finding", got, wantVerdict, head)
			}
			fd := got.Findings[0]
			if fd.Location != finding.Location || fd.Verified == nil || fd.Verified.Origin != tc.checker ||
				fd.Carries != tc.carries || fd.Disposition != wantDisposition ||
				fd.Capped != tc.capped || fd.CappedOutsideChange != tc.capped || (fd.Draft != nil) != tc.capped {
				t.Errorf("finding = %+v, want %s at %v with verified origin %s and capped = %t", fd, wantDisposition, finding.Location, tc.checker, tc.capped)
			}
			if tc.capped {
				comments := f.state().Comments[70]
				body := comments[len(comments)-1].Body
				briefHas(t, body, []string{"capped because it carries no earlier block, its verified origin is main, and this pull request's own diff does not add its line"}, []string{"unchanged line"})
			}
		})
	}
}

// A review must disclose the combined filing limit before merge while keeping
// its approval and all draft work. A limit checked only at filing hides the
// refusal until after merge, and a limit used for the verdict blocks the PR.
func TestReviewWarnsBeforeMergeWhenCombinedDraftsExceedLimit(t *testing.T) {
	raw := jobstest.ReviewResultJSON(ledger.OutcomeApprove, jobstest.FollowUpAt("a.go", 1, filingtest.TableDraft()))
	h := &scriptedReviewer{results: []string{raw, jobstest.ConfirmReview(raw)}}
	f, head := reviewFixture(t, h, false, "")
	f.s.config().Limits.FiledDrafts = 2
	started := time.Now()
	kept := decidetest.DuplicateInstance()
	kept.Added = ledger.Location{Path: "a.go", Line: 3}
	kept.Decision = ledger.DecisionIssue
	removed := kept
	removed.Added.Line = 4
	f.record(
		decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head), decidetest.WithStarted(started)),
		ledger.Attempt{
			Role:        config.RoleArchitecture,
			Outcome:     ledger.OutcomeStructured,
			Head:        head,
			Started:     started.Add(time.Second),
			Instances:   []ledger.Instance{kept, removed},
			JudgedLines: []string{"line 3", "line that no longer exists"},
		},
	)
	f.postDrafts(started, filingtest.LeaseDraft())

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	reviews := f.postedReviews()
	if len(reviews) != 1 || reviews[0].Verdict != ledger.OutcomeApprove || len(followUpDrafts(reviews[0].Findings)) != 1 {
		t.Fatalf("want the review approved with its draft intact, got %+v", reviews)
	}
	if notes := f.commentsOn(70, "**Follow-up filing limit.**"); len(notes) != 1 || !strings.Contains(notes[0], "3 drafts; the limit is 2") {
		t.Fatalf("want a pre-merge notice including the surviving architectural draft, got %q", notes)
	}
	if got := f.next(); got.Kind != decide.ActMerge {
		t.Fatalf("review warning changed merge readiness to %s (%s)", got.Kind, got.Reason)
	}

	f.edit(func(st *githubtest.State) { st.PR.State, st.PR.Merged = "closed", true })
	f.must()
	assertHeld(t, f)
	if len(f.created()) != 0 {
		t.Errorf("want the over-limit batch refused before any draft is filed")
	}
}
