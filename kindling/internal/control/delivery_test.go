package control

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/statusboard"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject a check that never reports its activity, or keeps reporting it after
// the configured command exits and the job returns to handling the result.
func TestDeliveryCheckReportsAndRestoresActivity(t *testing.T) {
	f := newFixture(t)
	f.fakeDelivery(&scriptedReviewer{})
	s, n := f.s, 7
	s.setSlots(1)
	s.config().Commands.Check = []string{"bash", "-ec", holdChild}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checkout, err := s.attempts.Context(&attempt.Job{Issue: n}).Checkout(ctx, s.id.defaultRef(), false)
	if err != nil {
		t.Fatal(err)
	}
	work := checkout.Dir()
	checked := make(chan error, 1)
	startJob(t, s, ctx, n, func(ctx context.Context, j *attempt.Job) error {
		j.NoteAttempt(nil)
		tree := s.attempts.Tree(j, work)
		if report, err := tree.Shell(ctx, false); report != "" || err != nil {
			checked <- fmt.Errorf("load test shell: %s (%v)", report, err)
			return nil
		}
		ok, report, err := tree.Check(ctx, nil, false)
		if !ok || err != nil {
			checked <- fmt.Errorf("check failed: %s (%v)", report, err)
		} else {
			checked <- nil
		}
		<-ctx.Done()
		return nil
	})
	assertActivity := func(want string) {
		t.Helper()
		rows := s.snapshot().SlotRows
		if len(rows) != 1 || rows[0].State != "held" || rows[0].Job == nil {
			t.Fatalf("expected one held slot, got %+v", rows)
		}
		if j := rows[0].Job; j.Number != n || j.Activity != want {
			t.Errorf("slot job = %+v, want #%d %q", j, n, want)
		}
	}
	waitSwitchMarker(t, work, "ready")
	assertActivity("running checks")
	releaseSwitchChild(t, work)
	select {
	case err := <-checked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("check did not finish")
	}
	assertActivity("handling the agent's result")
}

type publicationGitHub struct {
	githubtest.GitHub
	recordWrite func(*http.Request) error
}

func (g publicationGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		if err := g.recordWrite(r); err != nil {
			return nil, err
		}
	}
	return g.GitHub.RoundTrip(r)
}

// Reject activity set only in the push or the ledger write, which can label
// ledger writes to issue 7 but miss the PR write. Also reject setting it after
// the write, only on create, or without restoring the previous activity.
func TestGitHubPublicationReportsAndRestoresActivity(t *testing.T) {
	const reviewPost = "POST /repos/o/r/issues/70/comments"
	openPR := func(ctx context.Context, s *Kindling, j *attempt.Job, o observe.Observation) error {
		return s.delivery.Apply(ctx, o.Issue.Number, j.ShowStep, openedPR{})
	}
	for _, tc := range []struct {
		name       string
		request    string
		createPR   bool
		seedReview bool
		publish    func(context.Context, *Kindling, *attempt.Job, observe.Observation) error
	}{
		{name: "create PR", request: "POST /repos/o/r/pulls", createPR: true, publish: openPR},
		{name: "edit PR", request: "PATCH /repos/o/r/pulls/70", publish: openPR},
		{
			name:    "record review",
			request: reviewPost,
			publish: func(ctx context.Context, s *Kindling, j *attempt.Job, o observe.Observation) error {
				rec := decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeApprove, o.PR.Head.SHA, decidetest.WithStarted(time.Now()))
				return s.delivery.Apply(ctx, j.Issue, j.ShowStep, publishedReview{pr: o.PR.Number, review: *o.Review, rec: rec})
			},
		},
		{
			name:    "carry review",
			request: reviewPost,
			publish: func(ctx context.Context, s *Kindling, j *attempt.Job, o observe.Observation) error {
				rec := decidetest.ReviewRow(config.RoleRechecker, ledger.OutcomeHolds, "rebased", decidetest.WithStarted(time.Now()))
				return s.delivery.Apply(ctx, j.Issue, j.ShowStep, carried{pr: o.PR.Number, source: *o.Review, head: "rebased", note: "Review still applies.", rec: rec})
			},
		},
		{
			name:    "record scout",
			request: reviewPost,
			publish: func(ctx context.Context, s *Kindling, j *attempt.Job, o observe.Observation) error {
				rec := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(o.PR.Head.SHA), decidetest.WithStarted(time.Now()))
				return s.delivery.Apply(ctx, j.Issue, j.ShowStep, scouted{pr: o.PR.Number, report: issue.ScoutReport{Started: rec.Started, Head: rec.Head}, rec: rec})
			},
		},
		{
			name:    "record architecture",
			request: reviewPost,
			publish: func(ctx context.Context, s *Kindling, j *attempt.Job, o observe.Observation) error {
				return s.delivery.Apply(ctx, j.Issue, j.ShowStep, recordedJudgment{pr: o.PR.Number, rec: ledger.Attempt{Started: time.Now(), Head: o.PR.Head.SHA}, show: true})
			},
		},
		{
			name:       "drop nits",
			seedReview: true,
			publish: func(ctx context.Context, s *Kindling, j *attempt.Job, o observe.Observation) error {
				// An interrupted attempt drops the nits before the job asks for anything.
				o.Ledger.Attempts = append(o.Ledger.Attempts, ledger.Attempt{Nit: true, From: o.PR.Head.SHA, Outcome: ledger.OutcomeAbandoned})
				update, err := s.jobs.Nits.Run(ctx, nil, o.Snapshot)
				if err != nil {
					return err
				}
				return s.delivery.Apply(ctx, j.Issue, j.ShowStep, update)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s, ctx := f.s, t.Context()
			s.setSlots(1)
			o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}}
			n := o.Issue.Number
			if !tc.createPR {
				o.PR = githubtest.OpenPR("original", true)
				o.PR.Head.Ref = issue.BranchName(n)
				f.edit(func(st *githubtest.State) { st.PR = o.PR })
				o.Review = &issue.Review{Head: o.PR.Head.SHA, Verdict: ledger.OutcomeApprove}
			}
			request := tc.request
			if tc.seedReview {
				o.Review.Nits.Status = issue.NitPending
				rec := decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeApprove, o.PR.Head.SHA, decidetest.WithStarted(time.Now()))
				if err := s.delivery.Apply(ctx, n, nil, publishedReview{pr: o.PR.Number, review: *o.Review, rec: rec}); err != nil {
					t.Fatal(err)
				}
				review := f.document().PullRequests[o.PR.Number].Reviews[0]
				request = fmt.Sprintf("PATCH /repos/o/r/issues/comments/%d", review.Display.ID)
			}

			activity := func() string {
				s.mu.Lock()
				defer s.mu.Unlock()
				return statusboard.DescribeActivity(s.statusJobLocked(n).Activity(), s.sched.Snapshot().Slots[n])
			}
			writes := make(map[string]string)
			transport := publicationGitHub{
				GitHub: githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
				recordWrite: func(r *http.Request) error {
					writes[r.Method+" "+r.URL.Path] = activity()
					return nil
				},
			}
			f.transport.use(transport)

			var publishErr error
			var after string
			startJob(t, s, ctx, n, func(ctx context.Context, j *attempt.Job) error {
				j.NoteAttempt(nil)
				publishErr = tc.publish(ctx, s, j, o)
				after = activity()
				return publishErr
			})
			s.inflight.Wait()
			if publishErr != nil {
				t.Fatal(publishErr)
			}
			got, ok := writes[request]
			if !ok {
				t.Fatalf("missing %s in writes: %v", request, writes)
			}
			if want := "updating GitHub"; got != want {
				t.Errorf("activity during %s = %q, want %q", request, got, want)
			}
			if want := "handling the agent's result"; after != want {
				t.Errorf("activity after publication = %q, want %q", after, want)
			}
		})
	}
}

// A retry that leaves its checkout unchanged must still pass the earlier
// patch to the next attempt, even if the retry started with other changes.
func TestDeliveryPreservesUnappliedKeptWork(t *testing.T) {
	for _, name := range []string{"clean checkout", "dirty checkout"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			n := ledger.Need{
				Kind:    ledger.NeedPrerequisite,
				Summary: "A dependency must land",
				What:    "The upstream API is missing",
				Why:     "It belongs to another change",
			}
			stop := mustTemplated(author.ImplementerResult{Status: "stopped", Need: n})
			h := &scriptedReviewer{results: []string{stop, stop}}
			f.fakeDelivery(h)

			ctx := context.Background()
			f.repo.Fetch()
			work, err := f.s.ws.Checkout(ctx, 7, "origin/main")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "partial.txt"), []byte("unfinished\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := f.s.ws.Keep(ctx, work, 7, "origin/main"); err != nil {
				t.Fatal(err)
			}
			base := f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
			f.repo.Fetch()

			for i := range 2 {
				work, err := f.s.ws.Checkout(ctx, 7, base)
				if err != nil {
					t.Fatal(err)
				}
				if name == "dirty checkout" {
					if err := os.WriteFile(filepath.Join(work, "replayed.txt"), []byte("replayed work\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := runDelivery(f.s, ctx, &attempt.Job{Issue: 7}, observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}}, work, author.Delivery{Profile: "two/c/low"}); err != nil {
					t.Fatal(err)
				}
				if len(h.specs) != i+1 {
					t.Fatalf("after attempt %d, got %d harness launches", i+1, len(h.specs))
				}
				patch, err := os.ReadFile(filepath.Join(h.specs[i].LaunchHostDir, "kept.patch"))
				if err != nil || !strings.Contains(string(patch), "+unfinished\n") {
					t.Fatalf("attempt %d received kept.patch = %q, err = %v", i+1, patch, err)
				}
			}
		})
	}
}

// The environment stop must leave both HEAD and the branch alone. The model
// resumes with the report while the check runs only after it reports done.
func TestDeliveryReloadsWithoutCheckingOrCommitting(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Limits.Reloads = 2
	base := f.approvedPR(func(dir string) {
		write(t, "prior.txt")(dir)
		write(t, "flake.lock")(dir)
	})
	n := environmentNeed()
	h := &scriptedReviewer{
		results: []string{mustTemplated(author.ImplementerResult{Status: "stopped", Need: n}), replanDelivery},
		scripts: []string{
			"printf unfinished > delivery.txt",
			fmt.Sprintf("test -f delivery.txt && test ! -e checked && test \"$(git rev-parse HEAD)\" = %s && "+
				"test \"$(git ls-remote origin refs/heads/%s | cut -f1)\" = %s", base, issue.BranchName(7), base),
		},
	}
	f.fakeDelivery(h)
	f.s.config().Commands.Check = []string{"bash", "-ec", "touch checked"}

	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	work, err := f.s.ws.Checkout(ctx, 7, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := runDelivery(f.s, ctx, jobOf(o), o, work, author.Delivery{Profile: "two/c/low", Expected: base, Resume: "s1"}); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || h.specs[1].Resume != "s1" ||
		!strings.Contains(h.specs[1].Brief, "bash: provided") ||
		!strings.Contains(h.specs[1].Brief, "kindling-test-tool: not on PATH") {
		t.Fatalf("harness turns = %+v", h.specs)
	}
	got := f.document().Ledger.Last()
	if got == nil || got.Outcome != ledger.OutcomeDone || !got.Resumed || got.Rounds != 1 {
		t.Fatalf("attempt = %+v, want a resumed delivery with one round", got)
	}
	if content := f.repo.Run(f.repo.Origin, "show", issue.BranchName(7)+":delivery.txt"); content != "unfinished" {
		t.Errorf("pushed file = %q", content)
	}
}

// The next fresh delivery receives both the ledger handover and the stopped
// attempt's uncommitted files. A successful push then deletes the snapshot.
func TestDeliveryKeepsStoppedWorkUntilPush(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	base := f.approvedPR(func(dir string) {
		write(t, "prior.txt")(dir)
		write(t, "flake.lock")(dir)
	})
	n := ledger.Need{
		Kind:    ledger.NeedHandover,
		Summary: "Partial implementation",
		What:    "Wrote the first part",
		Why:     "More work remains",
		State:   "partial.txt exists",
		Suggest: "retry",
	}
	h := &scriptedReviewer{
		results: []string{mustTemplated(author.ImplementerResult{Status: "stopped", Need: n}), replanDelivery},
		scripts: []string{
			"printf unfinished > partial.txt && touch updated-shell",
			fmt.Sprintf(`[[ "$SHELL_SETTING" == new && "$(cat partial.txt)" == unfinished &&
			    "$(git rev-parse HEAD)" == %s && -z "$(git ls-files -- partial.txt)" ]]`, base),
		},
	}
	f.fakeDelivery(h)
	f.s.config().Commands.Prepare = []string{"bash", "-ec", `if test -f updated-shell; then test "$SHELL_SETTING" = new; fi`}

	ctx := context.Background()
	const ref = "refs/kindling/kept/issue-7"
	for i := range 2 {
		o, err := f.s.reader.Read(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		work, err := f.s.ws.Checkout(ctx, 7, base)
		if err != nil {
			t.Fatal(err)
		}
		brief, err := briefsFor(f.s).ImplementBrief(ctx, o.Snapshot, &issue.Fix{Head: base})
		if err != nil {
			t.Fatal(err)
		}
		if err := runDelivery(f.s, ctx, jobOf(o), o, work, author.Delivery{Expected: base, Profile: "two/c/low", Brief: brief}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if got := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); got != base {
				t.Fatalf("stopped attempt pushed %s, want the original %s", got, base)
			}
			if content := f.repo.Run(f.repo.WS.Mirror(), "show", ref+":partial.txt"); content != "unfinished" {
				t.Fatalf("kept file = %q", content)
			}
		}
	}
	if len(h.specs) != 2 || h.specs[1].Resume != "" || !strings.Contains(h.specs[1].Brief, n.What) ||
		!strings.Contains(h.specs[1].Brief, "work is applied to /work, uncommitted") {
		t.Fatalf("harness turns = %+v", h.specs)
	}
	if content := f.repo.Run(f.repo.Origin, "show", issue.BranchName(7)+":partial.txt"); content != "unfinished" {
		t.Errorf("pushed file = %q", content)
	}
	if got := f.repo.Run(f.repo.WS.Mirror(), "for-each-ref", "--format=%(refname)", ref); got != "" {
		t.Errorf("kept ref survived push: %s", got)
	}
	if got := f.document().Ledger.Last(); got == nil || got.Outcome != ledger.OutcomeDone || got.Role != config.RoleImplementer {
		t.Errorf("last attempt = %+v", got)
	}
}

// openedPR stores nothing and leaves a pull request to open or update.
type openedPR struct{}

func (openedPR) Apply(int, *issue.Document) error { return nil }

func (openedPR) PullRequest() (issue.PullRequest, bool) {
	return issue.PullRequest{Text: issue.PullRequestText{Title: "Deliver change", Summary: "Delivery summary"}}, true
}

// recordedJudgment stores a judgment as the architectural review's update does.
//
// Deliberate duplication: judged in jobs/architecture stores the same. Join them
// if this test can run the job.
type recordedJudgment struct {
	pr   int
	rec  ledger.Attempt
	show bool
}

func (r recordedJudgment) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	if r.show {
		d.AddArchitectures(r.pr, r.rec)
	}
	return nil
}

// Deliberate duplication: recordedReview in jobs/review stores the same. Join
// them if this test can run the review to publish one.
type publishedReview struct {
	pr     int
	review issue.Review
	rec    ledger.Attempt
}

func (r publishedReview) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	d.EditPR(r.pr, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Reviews, r.review, r.pr, issue.KeyMarker(issue.KindReview, ledger.TimeKey(r.rec.Started)), issue.RenderReview(r.review))
	})
	return nil
}
