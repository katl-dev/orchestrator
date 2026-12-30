package control

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject separate writes for a completed attempt and its result. The first
// comment request fails before posting, as it can during an operator stop.
func TestStoppedPublicationKeepsFinishedResult(t *testing.T) {
	finding := reviewResultJSON(ledger.OutcomeApprove, followUpAt("a.go", 1, filingtest.TableDraft()))
	for _, tc := range []struct {
		step    actionKind
		kind    string
		role    string
		outcome string
		results []string
	}{
		{actPlan, issue.KindPlan, config.RolePlanner, ledger.OutcomeDone, []string{planResult(t)}},
		{actReview, issue.KindReview, config.RoleReviewer, ledger.OutcomeApprove, []string{finding, confirmReview(finding)}},
		{actScout, issue.KindScout, config.RoleScout, ledger.OutcomeDone, []string{`{"searched":["similar code"],"candidates":[]}`}},
		{actRecheck, issue.KindReview, config.RoleRechecker, ledger.OutcomeHolds, []string{`{"verdict":"holds","summary":"The rewrite keeps the change."}`}},
	} {
		t.Run(tc.step.String(), func(t *testing.T) {
			results := tc.results
			var scripts []string
			if tc.step == actPlan {
				results = append(results, replanDelivery)
				scripts = []string{"", "printf delivered > delivery.txt"}
			}
			f, h := replanFixture(t, results, scripts...)
			cfg := f.s.config()
			cfg.Instructions = map[string]string{tc.role: tc.role, config.RoleChecker: config.RoleChecker}
			destination := 7
			if tc.step != actPlan {
				destination = 70
				head := f.approvedPR(write(t, "a.go"))
				switch tc.step {
				case actReview:
					f.clearReviews()
				case actScout:
					cfg.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1}
					cfg.Roles[config.RoleScout] = config.RoleSpec{Profiles: []string{"two/c/low"}}
				case actRecheck:
					cfg.Roles[config.RoleRechecker] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
					current := f.repo.Commit(issue.BranchName(7), map[string]string{"a.go": "rewritten\n"}, "resolve rebase")
					f.edit(func(st *githubtest.State) { st.PR.Head.SHA = current })
					f.record(f.ledger()[0], fixed(ledger.OutcomeDone, head, current))
				}
			}
			f.repo.Fetch()
			requireNext(t, f, tc.step)
			before := len(f.ledger())

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stopped := false
			transport := publicationGitHub{
				GitHub: githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
				recordWrite: func(r *http.Request) error {
					if r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/comments" {
						stopped = true
						cancel()
						return r.Context().Err()
					}
					return nil
				},
			}
			restore := f.transport.use(transport)
			if err := f.s.reconcile(ctx, 7); err != nil {
				t.Fatal(err)
			}
			f.s.jobs.Wait()
			if !stopped || len(h.specs) != len(tc.results) {
				t.Fatalf("publication interrupted = %v, launches = %d, want %d", stopped, len(h.specs), len(tc.results))
			}
			doc := f.document()
			attempts := doc.Ledger.Attempts[before:]
			if len(doc.Running) != 0 || len(attempts) != len(tc.results) ||
				attempts[0].Role != tc.role || attempts[0].Outcome != tc.outcome {
				t.Fatalf("running = %+v, completed = %+v", doc.Running, attempts)
			}
			if tc.step == actReview && (attempts[1].Role != config.RoleChecker || attempts[1].Outcome != ledger.OutcomeVerified) {
				t.Fatalf("checker did not finish with the review: %+v", attempts)
			}
			marker := issue.KeyMarker(tc.kind, ledger.TimeKey(attempts[0].Started))
			var pending *issue.Display
			doc.Displays(func(d *issue.Display) {
				if d.Marker == marker {
					pending = d
				}
			})
			if pending == nil || !pending.Pending || pending.ID != 0 || len(f.commentsOn(destination, marker)) != 0 {
				t.Fatalf("result should be stored and awaiting publication: %+v", pending)
			}

			restore()
			f.reopenStore()
			f.must()
			f.s.jobs.Wait()
			if err := f.s.publishPending(t.Context(), 7); err != nil {
				t.Fatal(err)
			}
			if got := f.commentsOn(destination, marker); len(got) != 1 || got[0] != pending.Text() {
				t.Fatalf("published result = %q, want one copy of %q", got, pending.Text())
			}
			for _, spec := range h.specs[len(tc.results):] {
				if spec.Instructions == tc.role || spec.Instructions == config.RoleChecker {
					t.Fatalf("restart repeated %s", spec.Instructions)
				}
			}
		})
	}
}

// Reject treating a killed command like a failed check.
func TestCancelledCommandHasNoReport(t *testing.T) {
	f, _ := replanFixture(t, nil)
	s, ctx := f.s, t.Context()
	tree, err := s.attempts.Context(&attempt.Job{Issue: 7}).Open(ctx, s.defaultRef())
	if err != nil {
		t.Fatal(err)
	}
	work, env := tree.Dir(), tree.(*attempt.Tree).Env()
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	var ok bool
	var report string
	done := make(chan struct{})
	go func() {
		defer close(done)
		ok, report, err = s.attempts.RunCommand(child, &attempt.Job{Issue: 7}, "check", []string{"bash", "-ec", holdChild}, env, work, false)
	}()
	waitSwitchMarker(t, work, "ready")
	cancel()
	<-done
	if ok || report != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled check = %v, %q, %v", ok, report, err)
	}
}

// Reject charging an author attempt for a prepare command killed by a stop.
func TestCancelledDeliveryPrepareLeavesNoAttempt(t *testing.T) {
	f, h := replanFixture(t, nil)
	f.s.config().Commands.Prepare = []string{"bash", "-ec", holdChild}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelNoPlan})
	})
	requireNext(t, f, actImplement)
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, f.s.ws.IssueWorktree(7), "ready")
	cancel()
	f.s.jobs.Wait()
	doc := f.document()
	if len(doc.Ledger.Attempts) != 0 || len(doc.Running) != 0 || len(h.specs) != 0 {
		t.Fatalf("cancelled prepare left attempts: ledger %+v, running %+v, launches %d", doc.Ledger.Attempts, doc.Running, len(h.specs))
	}
	if _, err := os.Stat(filepath.Join(f.s.ws.IssueDir(7), "last-check.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled prepare left a check report: %v", err)
	}
}

// Reject swallowing a timeout or replacing its report with a generic message
// that loses the command's output, including when refresh owns the deadline.
func TestCommandTimeoutKeepsFailedReport(t *testing.T) {
	f, _ := replanFixture(t, nil)
	s, ctx := f.s, t.Context()
	tree, err := s.attempts.Context(&attempt.Job{Issue: 7}).Open(ctx, s.defaultRef())
	if err != nil {
		t.Fatal(err)
	}
	work, env := tree.Dir(), tree.(*attempt.Tree).Env()
	s.config().Limits.AttemptTimeout.Duration = 2 * time.Second
	const output = "command-timeout-output"
	argv := []string{"bash", "-ec", "echo " + output + "; exec sleep 30"}
	ok, report, err := s.attempts.RunCommand(ctx, &attempt.Job{Issue: 7}, "check", argv, env, work, false)
	if ok || err != nil || !strings.Contains(report, "\n"+output+"\n") {
		t.Fatalf("timed out check = %v, %q, %v", ok, report, err)
	}
	s.config().Commands.Refresh = argv
	report, err = tree.Refresh(ctx)
	if err != nil || !strings.Contains(report, "\n"+output+"\n") {
		t.Fatalf("timed out refresh = %q, %v", report, err)
	}
}

// Reject confusing an interrupted diff with an unavailable reviewed head.
func TestRecheckDistinguishesCancelledDiffFromMissingHead(t *testing.T) {
	f, h := setupReplanFixture(newSerialFiling(t), nil)
	s := f.s
	reviewed := f.approvedPR(write(t, "a.go"))
	current := f.repo.Commit(issue.BranchName(7), map[string]string{"a.go": "rewritten\n"}, "resolve rebase")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = current })
	f.repo.Fetch()
	o, err := s.observe(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	before := len(f.ledger())
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "diff-stalled")
	const stall = `#!/bin/sh
for arg do
	if [ "$arg" = "$KINDLING_TEST_REVIEWED_DIFF" ]; then
		: > "$KINDLING_TEST_DIFF_MARKER" || exit 1
		exec sleep 30
	fi
done
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(stall), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_REVIEWED_DIFF", s.defaultRef()+"..."+reviewed)
	t.Setenv("KINDLING_TEST_DIFF_MARKER", marker)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gitwstest.CancelAt(t, marker, nil, func(ctx context.Context) error {
		err := runRecheck(s, ctx, jobOf(o), o, "two/c/low")
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled recheck returned %v", err)
		}
		return err
	})
	doc := f.document()
	if len(doc.Ledger.Attempts) != before || len(doc.Running) != 0 || len(h.specs) != 0 {
		t.Fatalf("cancelled diff left attempts: ledger %+v, running %+v, launches %d", doc.Ledger.Attempts, doc.Running, len(h.specs))
	}

	o.Review.Head = "unavailable"
	if err := runRecheck(s, t.Context(), jobOf(o), o, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	history := f.ledger()
	if len(history) != before+1 || history[before].Role != config.RoleRechecker || history[before].Outcome != ledger.OutcomeFailed ||
		!strings.Contains(history[before].Detail, "reviewed head unavailable") || len(h.specs) != 0 {
		t.Fatalf("missing head did not record a failed recheck: %+v", history)
	}
}
