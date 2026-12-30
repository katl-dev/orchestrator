package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject using the reduced spread paths or cached readiness as merge evidence.
// The peer edits only a test, while the newer head moves the code unchanged.
// Reject missing the peer when the newer issue reconciles first after resync.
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
			listed, advanceHead           bool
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
			{name: "held", dir: "src", edit: func(_ *github.PR, i *github.Issue) { i.Labels = []github.Label{{Name: issue.LabelActionNeeded}} }},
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
			{name: "listed source test", dir: "src", listed: true, wait: true},
			{name: "listed older head", dir: "src", listed: true, advanceHead: true, wait: true},
			{name: "listed unrelated", dir: "other", listed: true},
			{name: "listed unapproved", dir: "src", listed: true, unapproved: true},
			{name: "listed unavailable", dir: "src", listed: true, unavailable: true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				f := newFixture(t, issue.LabelTask)
				f.s.config().Merge.Queue = queued
				f.s.config().Architecture.Code = []string{"**/*.go"}
				f.s.config().Architecture.Tests = []string{"**/*_test.go"}
				f.s.config().Architecture.MinAdded = 100
				f.repo.Commit("main", map[string]string{"src/code.go": "package src\nfunc Run() {}\n"}, "source")
				f.approvedPR(func(dir string) {
					if err := os.MkdirAll(filepath.Join(dir, "dest"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(filepath.Join(dir, "src/code.go"), filepath.Join(dir, "dest/code.go")); err != nil {
						t.Fatal(err)
					}
				})
				head := f.repo.Commit(issue.BranchName(6), map[string]string{tc.dir + "/code_test.go": "package src\n"}, "test")
				if tc.unapproved {
					head = f.repo.Commit(issue.BranchName(6), map[string]string{"kindling/own.go": "package main\n"}, "own change")
				}
				if tc.twoMoves {
					f.repo.Run(f.repo.Origin, "checkout", "-q", issue.BranchName(6))
					if err := os.MkdirAll(filepath.Join(f.repo.Origin, "old_dest"), 0o755); err != nil {
						t.Fatal(err)
					}
					f.repo.Run(f.repo.Origin, "mv", "src/code.go", "old_dest/code.go")
					f.repo.Run(f.repo.Origin, "commit", "-qm", "older move")
					head = f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
					f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
				}
				f.repo.Run(f.repo.Origin, "branch", "other", "main")
				peer := githubtest.OpenPR(head, true)
				peer.Number, peer.Base.Ref, peer.Head.Ref = 60, "main", issue.BranchName(6)
				if tc.advanceHead {
					head = f.repo.Commit(issue.BranchName(6), map[string]string{tc.dir + "/updated_test.go": "package src\n"}, "updated test")
				}
				ghIssue := decidetest.OpenIssue(issue.LabelTask)
				ghIssue.Number, ghIssue.User.Login = 6, "a"
				if tc.initialEdit {
					tc.edit(peer, &ghIssue)
				}
				// Record an observation before the peer becomes unready or
				// disappears, to exercise the fresh-read requirement.
				f.edit(func(st *githubtest.State) {
					st.PR.Base.Ref = "main"
					st.MergeQueueOn = queued
					if tc.listed {
						st.ListGraph, st.Issue.User.Login = true, "me"
					}
					st.Others = map[int]githubtest.OtherIssue{6: {Issue: ghIssue}}
					st.OtherPRs = []github.PR{*peer}
				})
				if !tc.unreviewed {
					if err := f.s.store.Edit(6, func(d *issue.Document) {
						d.EditPR(peer.Number, func(p *issue.PullRequestRecords) {
							p.Reviews = append(p.Reviews, issue.DisplayRecord[issue.Review]{Value: issue.Review{Head: head, Verdict: ledger.OutcomeApprove}})
						})
					}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.listed {
					f.s.resync(ctx)
					if !f.s.poll.selected[6] || !f.s.poll.selected[7] {
						t.Fatalf("resync selected %v, want issues 6 and 7", f.s.poll.selected)
					}
					// Resync can count the peer toward the cap before its pass.
					if pr := f.entry(6).Overlap.PR; pr != 0 {
						t.Fatalf("lane already has observed overlap facts for peer PR #%d", pr)
					}
					if pr := f.s.board.Listed(6); pr == nil || pr.Number != peer.Number || pr.Head.SHA != peer.Head.SHA {
						t.Fatalf("resync listed peer %v, want #%d at %s", pr, peer.Number, peer.Head.SHA)
					}
					// Dequeue the resync work so only the move's pass can
					// put the peer back in the queue.
					for f.s.queueLen() > 0 {
						n, _ := f.s.sched.Next(ctx)
						f.s.sched.Done(n)
					}
				} else {
					o, err := f.s.reader.Read(ctx, 6)
					if err != nil {
						t.Fatal(err)
					}
					f.s.noteLane(&o)
				}
				if tc.advanceHead {
					f.edit(func(st *githubtest.State) { st.OtherPRs[0].Head.SHA = head })
				}
				if tc.edit != nil && !tc.initialEdit {
					tc.edit(peer, &ghIssue)
					f.edit(func(st *githubtest.State) {
						st.Others[6] = githubtest.OtherIssue{Issue: ghIssue}
						st.OtherPRs = []github.PR{*peer}
					})
				}
				if tc.stale {
					f.edit(func(st *githubtest.State) { st.OtherPRs[0].Head.SHA = f.repo.Run(f.repo.Origin, "rev-parse", "main") })
				}
				if tc.unavailable {
					f.edit(func(st *githubtest.State) { delete(st.Others, 6) })
				}
				if tc.pending {
					f.edit(func(st *githubtest.State) {
						st.MainSHA = head
						st.MainJobs = []github.Job{{Status: "in_progress"}}
					})
				}
				if tc.blocked {
					blocker := decidetest.OpenIssue()
					blocker.Number = 5
					f.edit(func(st *githubtest.State) {
						st.Others[5] = githubtest.OtherIssue{Issue: blocker}
						st.Edges = map[int][]int{6: {5}}
					})
					if err := f.s.store.Edit(6, func(d *issue.Document) {
						linked := decidetest.KindlingRow(ledger.OutcomeLinked)
						linked.Blockers = []int{5}
						d.Ledger.Attempts = []ledger.Attempt{linked}
					}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.behind {
					f.edit(func(st *githubtest.State) { st.BehindHeads = map[string]int{head: 1} })
				}
				if tc.inQueue {
					f.edit(func(st *githubtest.State) { st.OtherQueued = map[int]bool{peer.Number: true} })
				}
				if tc.top {
					f.s.rankBy(map[int]backlog.Key{7: {Number: 7, Priority: backlog.P0}})
				}
				f.must()
				st := f.state()
				if tc.wait {
					if githubtest.MergeRequested(st) || st.Enqueued != 0 || !strings.Contains(f.s.statuses.issues[7].Reason, "older ready overlapping PR #60") {
						t.Fatalf("move did not yield: %+v, writes %v", f.s.statuses.issues[7], st.Writes)
					}
					if !f.s.queued(6) {
						t.Fatal("older overlap was not requeued")
					}
					if tc.name == "source test" || tc.name == "listed source test" {
						// The next pass must stop waiting when the peer
						// ceases to qualify, even on the same mover head.
						f.edit(func(st *githubtest.State) {
							if queued {
								st.OtherQueued = map[int]bool{peer.Number: true}
							} else {
								st.OtherPRs[0].State = "closed"
							}
						})
						f.must()
						st = f.state()
						if queued && st.Enqueued != 1 || !queued && !githubtest.MergeRequested(st) {
							t.Fatalf("move kept waiting after peer delivered: %+v", f.s.statuses.issues[7])
						}
						if tc.listed && !queued {
							if err := f.s.reconcile(ctx, 6); err != nil {
								t.Fatal(err)
							}
							if f.s.board.Listed(6) != nil {
								t.Error("the closed peer is still in the listing")
							}
						}
					}
				} else if queued && st.Enqueued != 1 || !queued && !githubtest.MergeRequested(st) {
					t.Fatalf("move did not deliver: %+v, writes %v", f.s.statuses.issues[7], st.Writes)
				}
				if tc.twoMoves {
					o, err := f.s.reader.Read(ctx, 6)
					if err != nil {
						t.Fatal(err)
					}
					f.s.noteLane(&o)
					act := f.s.preferReadyOverlap(ctx, o, deriveUnder(f.s, o, decidetest.Limits))
					if !decide.MergeReady(act) {
						t.Fatalf("older move is blocked by newer move: %+v", act)
					}
				}
			})
		}
	}
}
