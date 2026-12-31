package nits_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author/authortest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/nits"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

func TestMain(m *testing.M) {
	if err := gitwstest.IsolateGit(); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

const capitalize = "sed -i '1s/^line/Line/' a.go"

// editTree is a real worktree whose checks are the fix and check commands.
type editTree struct {
	*jobstest.Tree
	dir, fix, check string
}

func (t editTree) Dir() string { return t.dir }

func (t editTree) Check(context.Context, []string, bool) (bool, string, error) {
	for _, script := range []string{t.fix, t.check} {
		if script == "" {
			continue
		}
		cmd := exec.Command("bash", "-ec", script)
		cmd.Dir = t.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return false, script + " failed: " + string(out), nil
		}
	}
	return true, "", nil
}

// nitRun is the nit edit of a real approved branch, whose agent runs a script.
type nitRun struct {
	t       *testing.T
	repo    *gitwstest.Repo
	cfg     *config.Config
	context *jobstest.Context
	tree    editTree
	o       issue.Snapshot
	head    string
	scripts []string
	replies []jobs.Reply
}

// newNitRun approves a head that adds a.go, with a nit at each of the paths.
// files are what else the approved change holds.
func newNitRun(t *testing.T, files map[string]string, nitPaths ...string) *nitRun {
	t.Helper()
	r := &nitRun{t: t, repo: gitwstest.NewRepo(t)}
	change := map[string]string{"a.go": "line 1\nline 2\n"}
	for name, content := range files {
		change[name] = content
	}
	r.head = r.repo.Commit(issue.BranchName(7), change, "change")
	implementer, err := roles.Load("implementer")
	if err != nil {
		t.Fatal(err)
	}
	r.cfg = &config.Config{
		Roles:     map[string]config.RoleSpec{config.RoleImplementer: {Profiles: []string{"two/c/low", "two/d/low"}}},
		Templates: map[string]*roles.Template{config.RoleImplementer: implementer},
	}
	pr := &github.PR{Number: 70, State: "open", Draft: true}
	pr.Head.SHA = r.head
	review := &issue.Review{Head: r.head, Verdict: ledger.OutcomeApprove, Nits: issue.ReviewNits{Status: issue.NitPending}}
	for i, path := range nitPaths {
		at := ledger.Location{Path: path, Line: 1}
		review.Findings = append(review.Findings, issue.Finding{
			Location:    at,
			Severity:    issue.SeverityNit,
			Disposition: reviewpolicy.Nit,
			Body:        fmt.Sprintf("Reword number %d.", i),
		})
	}
	r.o = issue.Snapshot{Issue: github.Issue{Number: 7, State: "open"}, PR: pr, Review: review}
	r.scripts = []string{capitalize}
	r.replies = []jobs.Reply{done(t)}
	return r
}

func done(t *testing.T) jobs.Reply {
	t.Helper()
	return reply(t, author.ImplementerResult{Status: ledger.OutcomeDone, Summary: "Edited.", CommitSubject: "Edit"})
}

func reply(t *testing.T, result author.ImplementerResult) jobs.Reply {
	t.Helper()
	raw, err := authortest.Render(result)
	if err != nil {
		t.Fatal(err)
	}
	return jobs.Reply{Result: []byte(raw), Session: "s1"}
}

func (r *nitRun) run() issue.Update {
	r.t.Helper()
	if err := r.repo.WS.Sync(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	dir, err := r.repo.WS.Checkout(r.t.Context(), 7, r.head)
	if err != nil {
		r.t.Fatal(err)
	}
	r.tree.Tree, r.tree.dir = &jobstest.Tree{}, dir
	r.context = &jobstest.Context{Tree: r.tree}
	r.context.Answer = func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		i := len(r.context.Turns) - 1
		if i >= len(r.replies) {
			return jobs.Reply{}, fmt.Errorf("turn %d is not scripted", i+1)
		}
		if i < len(r.scripts) && r.scripts[i] != "" {
			cmd := exec.Command("bash", "-ec", r.scripts[i])
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				return jobs.Reply{}, fmt.Errorf("%w: %s", err, out)
			}
		}
		return r.replies[i], nil
	}
	get := func() *config.Config { return r.cfg }
	mechanic := &author.Mechanic{Config: get, CanResume: func(string) bool { return true }, Halt: func() error { return nil }}
	update, err := nits.New(get, func() string { return "origin/main" }, mechanic, r.repo.WS).Run(r.t.Context(), r.context, r.o)
	if err != nil {
		r.t.Fatal(err)
	}
	return update
}

// delivered is the update as the delivery of an edit.
func (r *nitRun) delivered(update issue.Update) issue.Delivery {
	r.t.Helper()
	d, ok := update.(issue.Delivery)
	if !ok || d.Carry == nil || len(d.Batch) != 1 {
		r.t.Fatalf("update = %#v, want the delivery of one edit carrying the review", update)
	}
	return d
}

// stored applies the update to a record holding the approval, and returns it
// with the approval's nit status.
func (r *nitRun) stored(update issue.Update) (issue.Document, issue.ReviewNits) {
	r.t.Helper()
	var doc issue.Document
	doc.EditPR(70, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Reviews, *r.o.Review, 70, "approval", "approval")
	})
	if err := update.Apply(7, &doc); err != nil {
		r.t.Fatal(err)
	}
	return doc, doc.PullRequests[70].Reviews[0].Value.Nits
}

func (r *nitRun) requireDropped(update issue.Update, why string) issue.Document {
	r.t.Helper()
	doc, got := r.stored(update)
	if got.Status != issue.NitDropped || !strings.Contains(got.Reason, why) || doc.Push != nil {
		r.t.Fatalf("nits = %+v, push %+v, want them dropped for %q", got, doc.Push, why)
	}
	return doc
}

// Reject committing the edit on top of the head, rewording its message,
// pushing without a lease on the approved head, or claiming decisions.
func TestNitEditAmendsTheApprovedHead(t *testing.T) {
	r := newNitRun(t, nil, "a.go")
	r.scripts[0] += "\necho 'another line in the same file' >> a.go"

	got := r.delivered(r.run())

	edit := got.Batch[0]
	if !edit.Nit || edit.From != r.head || edit.Head == r.head || got.Expected != r.head {
		t.Fatalf("delivery = %+v, want an edit of %s", got, r.head)
	}
	show := func(rev string) string {
		return r.repo.Run(r.repo.WS.IssueWorktree(7), "show", "-s", "--format=%P%n%B", rev)
	}
	if show(edit.Head) != show(r.head) {
		t.Errorf("amended = %q, want the parent and message of %q", show(edit.Head), show(r.head))
	}
	if got.Carry.Source.Nits.Status != issue.NitMade || got.Carry.Source.Head != r.head {
		t.Errorf("carried review = %+v, want the approval with its nits made", got.Carry.Source)
	}
	if edit.Decisions == nil || len(edit.Decisions) != 0 {
		t.Errorf("account = %+v, want an empty list", edit.Decisions)
	}
}

// Reject letting the approved change's files override the implementer's globs,
// whether the agent or a fix command writes the forbidden file.
func TestNitEditRespectsImplementerPaths(t *testing.T) {
	const forbidden = "echo 'extra' >> README.md"
	for _, fixCommand := range []bool{false, true} {
		t.Run(fmt.Sprintf("fix-command=%t", fixCommand), func(t *testing.T) {
			r := newNitRun(t, map[string]string{"README.md": "Read me.\n"}, "a.go")
			implementer := r.cfg.Roles[config.RoleImplementer]
			implementer.Paths = []string{"**/*.go"}
			r.cfg.Roles[config.RoleImplementer] = implementer
			if fixCommand {
				r.tree.fix = forbidden
			} else {
				r.scripts[0] += "\n" + forbidden
			}

			update := r.run()

			doc := r.requireDropped(update, `"README.md"`)
			if _, got := r.stored(update); !strings.Contains(got.Reason, "configured paths") {
				t.Errorf("reason does not explain the role restriction: %s", got.Reason)
			}
			brief := r.context.Turns[0].Text
			if len(r.context.Turns) != 1 || strings.Contains(brief, `- "README.md"`) || !strings.Contains(brief, `- "a.go"`) {
				t.Errorf("turns = %+v, want only a.go allowed", r.context.Turns)
			}
			if len(doc.Ledger.Attempts) != 1 || doc.Ledger.Attempts[0].Head != "" {
				t.Errorf("attempts = %+v, want the undelivered attempt with no head", doc.Ledger.Attempts)
			}
		})
	}
}

// Reject briefing the implementer on forbidden files or reporting their nits
// as made when the allowed edit succeeds.
func TestNitEditLeavesUneditableFindings(t *testing.T) {
	for _, tc := range []struct{ path, bound string }{
		{"README.md", "the approved change or the implementer's configured paths"},
		{"b.go", "the approved change"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var files map[string]string
			if tc.path == "README.md" {
				files = map[string]string{tc.path: "Read me.\n"}
			}
			r := newNitRun(t, files, "a.go", tc.path)
			if files != nil {
				implementer := r.cfg.Roles[config.RoleImplementer]
				implementer.Paths = []string{"**/*.go"}
				r.cfg.Roles[config.RoleImplementer] = implementer
			}

			got := r.delivered(r.run())

			brief := r.context.Turns[0].Text
			if !strings.Contains(brief, "### a.go:1") || strings.Contains(brief, "### "+tc.path+":") {
				t.Errorf("brief should hold only the editable nit: %q", brief)
			}
			carried := got.Carry.Source.Nits
			if carried.Status != issue.NitMade || !slices.Equal(carried.Uneditable, []string{tc.path}) || !strings.Contains(carried.Reason, "outside "+tc.bound+",") {
				t.Errorf("carried nits = %+v, want %s left outside %s", carried, tc.path, tc.bound)
			}
		})
	}
}

// Reject launching an implementer that has no editable nits.
func TestNitEditSkipsWhenNoFindingIsEditable(t *testing.T) {
	r := newNitRun(t, nil, "b.go")

	update := r.run()

	r.requireDropped(update, `["b.go"] are outside the approved change`)
	if len(r.context.Turns) != 0 {
		t.Errorf("turns = %+v, want no attempt", r.context.Turns)
	}
}

// Reject starting on a later profile or an earlier author's session after the
// author has failed. The result repair may resume the nit's own session.
func TestNitAttemptStartsAfreshOnTheFirstProfile(t *testing.T) {
	r := newNitRun(t, nil, "a.go")
	r.o.Ledger.Attempts = []ledger.Attempt{
		decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("two/c/low"), decidetest.WithStarted(time.Now()), func(a *ledger.Attempt) { a.Session = "author-session" }),
		decidetest.FailedRow(config.RoleImplementer, "", decidetest.WithProfile("two/c/low"), decidetest.WithStarted(time.Now())),
	}
	r.replies = []jobs.Reply{{Result: []byte(`{"status":"done"}`), Session: "s1"}, done(t)}

	got := r.delivered(r.run())

	turns := r.context.Turns
	if got.Batch[0].Profile != "two/c/low" || len(turns) != 2 || turns[0].Session != "" || turns[1].Session != "s1" {
		t.Fatalf("edit = %+v, turns = %+v, want a fresh first-profile attempt with one same-session repair", got.Batch[0], turns)
	}
}

// Reject bounding the edit before fix commands, missing added or deleted
// paths, escalating an optional job, or repeating an interrupted nit attempt.
func TestNitEditDrops(t *testing.T) {
	need := ledger.Need{Kind: ledger.NeedMaintainer, Summary: "Needs judgment", What: "The edit is ambiguous.", Why: "It changes the meaning.", Category: ledger.CategoryRequirement, Scope: ledger.RequirementLocal, Do: "Choose the meaning."}
	for _, tc := range []struct {
		name, script, fix, check, reason, outcome string
		result                                    *author.ImplementerResult
		reply                                     *jobs.Reply
	}{
		{name: "stray edit", script: "echo extra >> a.txt", reason: `outside the approved change: "a.txt"`},
		{name: "new file", script: "touch stray.txt", reason: `outside the approved change: "stray.txt"`},
		{name: "deletion", script: "rm b.txt", reason: `outside the approved change: "b.txt"`},
		{name: "rename", script: "mv b.txt stray.txt", reason: `outside the approved change: "b.txt", "stray.txt"`},
		{name: "fix command touches another file", fix: "echo extra >> a.txt", reason: `outside the approved change: "a.txt"`},
		{name: "failed checks", check: "grep -q '^line 1$' a.go", reason: "checks still failing"},
		{name: "maintainer need", result: &author.ImplementerResult{Status: "stopped", Need: need}, reason: "Needs judgment", outcome: ledger.OutcomeNotMechanical},
		{name: "met", result: &author.ImplementerResult{Status: ledger.OutcomeMet, Met: author.MetClaim{Account: "This already holds.", Refs: []string{"a.go"}}}, reason: ledger.OutcomeNotMechanical},
		{name: "harness failure", reply: &jobs.Reply{Outcome: ledger.OutcomeFailed, Detail: "the harness exited"}, reason: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newNitRun(t, nil, "a.go")
			r.scripts[0] += "\n" + tc.script
			r.tree.fix, r.tree.check = tc.fix, tc.check
			if tc.result != nil {
				r.replies = []jobs.Reply{reply(t, *tc.result)}
			}
			if tc.reply != nil {
				r.replies = []jobs.Reply{*tc.reply}
			}

			doc := r.requireDropped(r.run(), tc.reason)

			if len(r.context.Turns) != 1 || len(doc.Ledger.Attempts) != 1 || tc.outcome != "" && doc.Ledger.Attempts[0].Outcome != tc.outcome {
				t.Errorf("turns = %d, attempts = %+v, want one attempt", len(r.context.Turns), doc.Ledger.Attempts)
			}
		})
	}

	t.Run("abandoned", func(t *testing.T) {
		r := newNitRun(t, nil, "a.go")
		r.o.Ledger.Attempts = []ledger.Attempt{
			decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeAbandoned, decidetest.WithFrom(r.head), func(a *ledger.Attempt) { a.Nit = true }),
		}

		r.requireDropped(r.run(), "interrupted")

		if len(r.context.Turns) != 0 {
			t.Errorf("turns = %+v, want the nit not attempted again", r.context.Turns)
		}
	})
}

// Reject leaving the approval of an earlier head, adding the restore as a
// rewrite, or keeping the made status on a head whose edit failed CI. An edit
// recorded as a fixer's is restored the same way.
func TestRestoreNitsStagesTheApprovedHead(t *testing.T) {
	for _, role := range []string{config.RoleImplementer, config.RoleFixer} {
		t.Run(role, func(t *testing.T) {
			r := newNitRun(t, nil, "a.go")
			o := r.o
			pr := *o.PR
			pr.Head.SHA = "edited"
			o.PR = &pr
			o.Ledger.Attempts = []ledger.Attempt{{Role: role, Nit: true, From: r.head, Head: "edited", Outcome: ledger.OutcomeDone}}
			o.CIFailed = []github.Job{{Name: "validate"}}
			made := *o.Review
			made.Head, made.Nits = "edited", issue.ReviewNits{Status: issue.NitMade}
			var doc issue.Document
			doc.EditPR(70, func(p *issue.PullRequestRecords) {
				issue.AddRecord(&p.Reviews, made, 70, "carried", "carried")
			})

			update, err := nits.NewRestore(r.repo.WS).Run(t.Context(), nil, o)
			if err != nil {
				t.Fatal(err)
			}
			if err := update.Apply(7, &doc); err != nil {
				t.Fatal(err)
			}

			push := doc.Push
			if push == nil || push.Expected != "edited" || push.Carry == nil {
				t.Fatalf("push = %+v, want one leased on the edit, carrying the review", push)
			}
			if got := doc.Ledger.Attempts[push.Attempt]; got.Head != r.head || got.From != "edited" {
				t.Errorf("row = %+v, want the approved head restored", got)
			}
			if got := push.Carry.Source.Nits; got.Status != issue.NitDropped || !strings.Contains(got.Reason, "validate") {
				t.Errorf("carried nits = %+v, want them dropped naming the failed job", got)
			}
			doc.SettlePush(7, true)
			if doc.Ledger.RewriteOf(r.head, "edited") {
				t.Error("the restore records a rewrite back to an ancestor")
			}
		})
	}
}
