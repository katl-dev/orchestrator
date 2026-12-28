package control

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type mergeObservationGitHub struct {
	fakeGitHub
	head        string
	onObserveCI func()
}

func (g mergeObservationGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/actions/runs" && r.URL.Query().Get("head_sha") == g.head {
		g.onObserveCI()
	}
	return g.fakeGitHub.RoundTrip(r)
}

// Reject serializing only the merge writes, which would let both PRs merge
// from observations of the same base, and counting only successful responses.
func TestReconcileReobservesAfterInterveningMerge(t *testing.T) {
	for _, tc := range []struct {
		name string
		lost bool
	}{
		{name: "merge succeeded"},
		{name: "merge response lost", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.s
			mergedHead := f.approvedPR(func(dir string) {
				if err := os.WriteFile(filepath.Join(dir, "first.go"), []byte("package first\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			})
			staleHead := f.repo.commit(branchName(6), map[string]string{"other/second.go": "package other\n"}, "second change")
			peer := openPR(staleHead, false)
			peer.Number, peer.Base.Ref, peer.Head.Ref = 60, "main", branchName(6)
			issue := openIssue()
			issue.Number, issue.User.Login = 6, "a"
			const firstMerge = "PUT pulls/70/merge"
			const staleMerge = "PUT pulls/60/merge"
			f.edit(func(st *ghState) {
				st.PR.Base.Ref = "main"
				st.Others = map[int]otherIssue{6: {Issue: issue}}
				st.OtherPRs = []github.PR{*peer}
				if tc.lost {
					st.FailOn, st.Lost = firstMerge, true
				}
			})
			if err := s.store.edit(6, func(d *issueDocument) {
				d.editPR(peer.Number, func(p *pullRequestRecords) {
					p.Reviews = append(p.Reviews, displayRecord[Review]{Value: Review{Head: staleHead, Verdict: outcomeApprove}})
				})
			}); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			transport := mergeObservationGitHub{
				fakeGitHub: fakeGitHub{file: f.file, origin: f.repo.origin},
				head:       staleHead,
				onObserveCI: sync.OnceFunc(func() {
					// The other pass has already read that its head is up to date.
					err := s.reconcile(ctx, 7)
					if tc.lost {
						if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
							t.Fatalf("merge with lost response returned %v, want HTTP 500", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
				}),
			}
			gh, err := github.New("o/r", testApp(t), transport, nil)
			if err != nil {
				t.Fatal(err)
			}
			s.gh = gh

			if err := s.reconcile(ctx, 6); err != nil {
				t.Fatal(err)
			}
			st := f.state()
			if st.MergedSHA != mergedHead || slices.Contains(st.Writes, staleMerge) {
				t.Fatalf("wanted only the intervening merge to land, got merged head %q and writes %v", st.MergedSHA, st.Writes)
			}
			if !s.queue.any(func(n int) bool { return n == 6 }, false) ||
				!strings.Contains(s.status[6].Reason, "default branch moved") {
				t.Fatalf("stale pass did not wait and requeue, status %+v", s.status[6])
			}

			f.edit(func(st *ghState) { st.BehindHeads = map[string]int{staleHead: 1} })
			if err := s.reconcile(ctx, 6); err != nil {
				t.Fatal(err)
			}
			if st := f.state(); slices.Contains(st.Writes, staleMerge) {
				t.Fatalf("the fresh pass merged a head behind the default branch: %v", st.Writes)
			}
		})
	}
}

type dependencyObservationGitHub struct {
	fakeGitHub
	method, path    string
	afterDependency func()
}

func (g *dependencyObservationGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := g.fakeGitHub.RoundTrip(r)
	if g.afterDependency != nil && r.Method == g.method && r.URL.Path == g.path {
		after := g.afterDependency
		g.afterDependency = nil // Filing can read the same routes.
		after()
	}
	return resp, err
}

// Reject admitting work from an old dependency read, tracking changes only
// against the directly blocked issue, or ignoring writes with lost responses.
func TestReconcileReobservesAfterInterveningDependencyLink(t *testing.T) {
	const task = 50
	for _, tc := range []struct {
		name         string
		blocked      int
		method, path string
		lost         bool
	}{
		{name: "direct link", blocked: task, method: http.MethodGet, path: "/repos/o/r/issues/50"},
		{name: "inherited link", blocked: 30, method: http.MethodPost, path: "/graphql"},
		{name: "lost response", blocked: task, method: http.MethodGet, path: "/repos/o/r/issues/50", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t, "kind/design")
			s := f.s
			a := designDone("h1")
			mergedDesign(f, a)
			ready := openIssue("kindling", labelTask)
			ready.Number, ready.Title = task, "Waiting issue"
			f.add(ready)
			if tc.blocked != task {
				f.addEpic(tc.blocked)
				f.edit(func(st *ghState) { st.Parents = map[int]int{task: tc.blocked} })
			}
			d := leaseDraft()
			d.Blocks = []int{tc.blocked}
			f.postDrafts(a.Started, d)
			if tc.lost {
				f.edit(func(st *ghState) { st.FailOn, st.Lost = "POST issues/50/dependencies/blocked_by", true })
			}

			ctx := t.Context()
			transport := &dependencyObservationGitHub{
				fakeGitHub: fakeGitHub{file: f.file, origin: f.repo.origin},
				method:     tc.method,
				path:       tc.path,
				afterDependency: func() {
					err := s.reconcile(ctx, 7)
					if tc.lost {
						if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
							t.Fatalf("filing with lost response returned %v, want HTTP 500", err)
						}
					} else if err != nil {
						t.Fatal(err)
					}
				},
			}
			gh, err := github.New("o/r", testApp(t), transport, nil)
			if err != nil {
				t.Fatal(err)
			}
			s.gh = gh

			if err := s.reconcile(ctx, task); err != nil {
				t.Fatal(err)
			}
			made, edges := f.created(), f.state().Edges[tc.blocked]
			if len(made) != 1 || made[0].State != "open" || !slices.Equal(edges, []int{made[0].Number}) {
				t.Fatalf("wanted one open draft blocking #%d, got drafts %v and blockers %v", tc.blocked, made, edges)
			}
			doc, err := s.store.load(task)
			if err != nil {
				t.Fatal(err)
			}
			queued := s.queue.any(func(n int) bool { return n == task }, false)
			if !queued || s.waiting[task] || s.running[task] != nil || len(doc.Ledger.Attempts) != 0 {
				t.Fatalf("stale pass left queued=%t, slot wait=%t, job=%v, attempts=%d", queued, s.waiting[task], s.running[task], len(doc.Ledger.Attempts))
			}
			if status, shown := s.status[task]; shown {
				t.Fatalf("stale pass published status %+v", status)
			}

			if err := s.reconcile(ctx, task); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("blocked by #%d", made[0].Number)
			if status := s.status[task]; status.Reason != want || s.waiting[task] {
				t.Fatalf("fresh pass has status %+v and slot wait=%t, want %q", status, s.waiting[task], want)
			}
		})
	}
}
