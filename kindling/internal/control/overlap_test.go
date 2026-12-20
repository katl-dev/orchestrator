package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject using the reduced spread paths or cached readiness as merge evidence.
// The peer edits only a test, while the newer head moves the code unchanged.
func TestReconcileMovePrefersReadyOverlap(t *testing.T) {
	for _, queued := range []bool{false, true} {
		mode := "squash"
		if queued {
			mode = "queue"
		}
		for _, tc := range []struct {
			name, dir                     string
			edit                          func(*github.PR, *github.Issue)
			initialEdit                   bool
			stale, unreviewed, unapproved bool
			unavailable, top, twoMoves    bool
			pending, behind, inQueue      bool
			blocked                       bool
			wait                          bool
		}{
			{name: "source test", dir: "src", wait: true},
			{name: "destination test", dir: "dest", wait: true},
			{name: "unrelated", dir: "other"},
			{name: "newer", dir: "src", initialEdit: true, edit: func(p *github.PR, _ *github.Issue) { p.Number = 80 }},
			{name: "held", dir: "src", edit: func(_ *github.PR, i *github.Issue) { i.Labels = []github.Label{{Name: labelActionNeeded}} }},
			{name: "conflict", dir: "src", edit: func(p *github.PR, _ *github.Issue) { p.Mergeable, p.MergeableState = new(false), "dirty" }},
			{name: "unreviewed", dir: "src", unreviewed: true},
			{name: "unapproved", dir: "src", unapproved: true},
			{name: "open prerequisite", dir: "src", blocked: true},
			{name: "pending CI", dir: "src", pending: true},
			{name: "behind peer", dir: "src", behind: true, wait: queued},
			{name: "queued peer", dir: "src", inQueue: true},
			{name: "different base", dir: "src", initialEdit: true, edit: func(p *github.PR, _ *github.Issue) { p.Base.Ref = "other" }},
			{name: "stale", dir: "src", stale: true},
			{name: "unavailable", dir: "src", unavailable: true},
			{name: "effective p0", dir: "src", top: true},
			{name: "two moves", dir: "src", twoMoves: true, wait: true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.s.config().Merge.Queue = queued
				f.s.config().Architecture.Code = []string{"**/*.go"}
				f.s.config().Architecture.Tests = []string{"**/*_test.go"}
				f.s.config().Architecture.MinAdded = 100
				f.repo.commit("main", map[string]string{"src/code.go": "package src\nfunc Run() {}\n"}, "source")
				f.approvedPR(func(dir string) {
					if err := os.MkdirAll(filepath.Join(dir, "dest"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(filepath.Join(dir, "src/code.go"), filepath.Join(dir, "dest/code.go")); err != nil {
						t.Fatal(err)
					}
				})
				head := f.repo.commit(branchName(6), map[string]string{tc.dir + "/code_test.go": "package src\n"}, "test")
				if tc.unapproved {
					head = f.repo.commit(branchName(6), map[string]string{"kindling/own.go": "package main\n"}, "own change")
				}
				if tc.twoMoves {
					f.repo.run(f.repo.origin, "checkout", "-q", branchName(6))
					if err := os.MkdirAll(filepath.Join(f.repo.origin, "old_dest"), 0o755); err != nil {
						t.Fatal(err)
					}
					f.repo.run(f.repo.origin, "mv", "src/code.go", "old_dest/code.go")
					f.repo.run(f.repo.origin, "commit", "-qm", "older move")
					head = f.repo.run(f.repo.origin, "rev-parse", "HEAD")
					f.repo.run(f.repo.origin, "checkout", "-q", "main")
				}
				f.repo.run(f.repo.origin, "branch", "other", "main")
				peer := openPR(head, true)
				peer.Number, peer.Base.Ref, peer.Head.Ref = 60, "main", branchName(6)
				issue := openIssue()
				issue.Number, issue.User.Login = 6, "a"
				if tc.initialEdit {
					tc.edit(peer, &issue)
				}
				// Record an observation before the peer becomes unready or
				// disappears, to exercise the fresh-read requirement.
				f.edit(func(st *ghState) {
					st.PR.Base.Ref = "main"
					st.MergeQueueOn = queued
					st.Others = map[int]otherIssue{6: {Issue: issue}}
					st.OtherPRs = []github.PR{*peer}
				})
				if !tc.unreviewed {
					if err := f.s.store.edit(6, func(d *issueDocument) {
						d.editPR(peer.Number, func(p *pullRequestRecords) {
							p.Reviews = append(p.Reviews, displayRecord[Review]{Value: Review{Head: head, Verdict: outcomeApprove}})
						})
					}); err != nil {
						t.Fatal(err)
					}
				}
				o, err := f.s.observe(context.Background(), 6)
				if err != nil {
					t.Fatal(err)
				}
				f.s.noteLane(&o)
				if tc.edit != nil && !tc.initialEdit {
					tc.edit(peer, &issue)
					f.edit(func(st *ghState) {
						st.Others[6] = otherIssue{Issue: issue}
						st.OtherPRs = []github.PR{*peer}
					})
				}
				if tc.stale {
					f.edit(func(st *ghState) { st.OtherPRs[0].Head.SHA = f.repo.run(f.repo.origin, "rev-parse", "main") })
				}
				if tc.unavailable {
					f.edit(func(st *ghState) { delete(st.Others, 6) })
				}
				if tc.pending {
					f.edit(func(st *ghState) {
						st.MainSHA = head
						st.MainJobs = []github.Job{{Status: "in_progress"}}
					})
				}
				if tc.blocked {
					blocker := openIssue()
					blocker.Number = 5
					f.edit(func(st *ghState) {
						st.Others[5] = otherIssue{Issue: blocker}
						st.Edges = map[int][]int{6: {5}}
					})
					if err := f.s.store.edit(6, func(d *issueDocument) {
						linked := kindlingRow(outcomeLinked)
						linked.Blockers = []int{5}
						d.Ledger.Attempts = []Attempt{linked}
					}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.behind {
					f.edit(func(st *ghState) { st.BehindHeads = map[string]int{head: 1} })
				}
				if tc.inQueue {
					f.edit(func(st *ghState) { st.OtherQueued = map[int]bool{peer.Number: true} })
				}
				if tc.top {
					f.s.ranks = map[int]rankKey{7: {number: 7, priority: p0}}
				}
				f.must()
				st := f.state()
				if tc.wait {
					if merged(st) || st.Enqueued != 0 || !strings.Contains(f.s.status[7].Reason, "older ready overlapping PR #60") {
						t.Fatalf("move did not yield: %+v, writes %v", f.s.status[7], st.Writes)
					}
					if !f.s.queue.any(func(n int) bool { return n == 6 }, false) {
						t.Fatal("older overlap was not requeued")
					}
					if tc.name == "source test" {
						// The next pass must stop waiting when the peer
						// ceases to qualify, even on the same mover head.
						f.edit(func(st *ghState) {
							if queued {
								st.OtherQueued = map[int]bool{peer.Number: true}
							} else {
								st.OtherPRs[0].State = "closed"
							}
						})
						f.must()
						st = f.state()
						if queued && st.Enqueued != 1 || !queued && !merged(st) {
							t.Fatalf("move kept waiting after peer delivered: %+v", f.s.status[7])
						}
					}
				} else if queued && st.Enqueued != 1 || !queued && !merged(st) {
					t.Fatalf("move did not deliver: %+v, writes %v", f.s.status[7], st.Writes)
				}
				if tc.twoMoves {
					o, err := f.s.observe(context.Background(), 6)
					if err != nil {
						t.Fatal(err)
					}
					f.s.noteLane(&o)
					act := f.s.preferReadyOverlap(context.Background(), o, derive(o, testLimits))
					if !mergeReady(act) {
						t.Fatalf("older move is blocked by newer move: %+v", act)
					}
				}
			})
		}
	}
}
