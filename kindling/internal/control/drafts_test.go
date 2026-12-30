package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

// Reject omitting, altering, or repeating a workflow, placing it inside the
// draft body's open fence, and changing the format of drafts without workflows.
func TestRenderDraftsShowsWorkflow(t *testing.T) {
	w := &roles.OperatorWorkflow{
		Start: "A runner with leases on disk", Commands: "ssh operator@runner.example seter-runner --check-leases",
		Progress: "Each malformed lease is named.", Errors: "Remove the named lease and rerun.", End: "Every lease parses.",
	}
	first := issue.Draft{
		Title: "Check leases", Kind: issue.DraftTask, Key: "check-leases", Workflow: w,
		Body: "Check leases on disk.\n\n```text\nmalformed lease",
	}
	second := issue.Draft{Title: "Choose a format", Kind: issue.DraftDesign, Key: "choose-format", Body: "Decide the lease format."}
	started := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	got := issue.RenderDrafts(config.RoleDesigner, issue.AttemptDrafts{Started: started, Drafts: []issue.Draft{first, second}})
	workflow := w.Markdown()
	if strings.Count(got, workflow) != 1 {
		t.Fatalf("want exactly one shared workflow rendering:\n%s", got)
	}
	if pos := strings.Index(got, workflow); pos >= strings.Index(got, first.Body) || pos >= strings.Index(got, "### 2.") || !strings.Contains(got, "task (key check-leases)\n\n"+workflow) {
		t.Errorf("workflow must follow the first draft key and precede its body and the second heading:\n%s", got)
	}

	got = issue.RenderDrafts(config.RoleDesigner, issue.AttemptDrafts{Started: started, Drafts: []issue.Draft{second}})
	want := "**Kindling drafts** from the designer attempt of 2026-01-02 03:04. Kindling files the drafts of the merged change before closing this issue.\n\n" +
		"### 1. Choose a format\n\ndesign (key choose-format)\n\nDecide the lease format.\n\n\n"
	if got != want {
		t.Errorf("draft without workflow rendered as %q, want %q", got, want)
	}
}

// designerHarness stands in for the designer: each run writes a documentation
// file, keeps the brief it was given, and ends its turn with the next of
// results, the last one repeating.
type designerHarness struct {
	dir     string
	results []string
	calls   int
	schemas []json.RawMessage // the result schema of each run
}

func (*designerHarness) Name() string                     { return "two" }
func (*designerHarness) Capabilities() agent.Capabilities { return agent.Capabilities{} }

func (h *designerHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	h.calls++
	h.schemas = append(h.schemas, spec.ResultSchema)

	if err := os.WriteFile(h.brief(h.calls), []byte(spec.Brief), 0o644); err != nil {
		return agent.Launch{}, err
	}
	return agent.Launch{Argv: []string{"bash", "-ec", "mkdir -p docs && printf 'a design\\n' > docs/design.md\nprintf 'done\\n'"}}, nil
}

func (h *designerHarness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	out, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	if string(out) != "done\n" {
		return fmt.Errorf("fake attempt did not finish: %q", out)
	}
	result := h.results[min(h.calls, len(h.results))-1]
	if err := emit(agent.Event{Kind: agent.EventResult, Result: json.RawMessage(result)}); err != nil {
		return err
	}
	return emit(agent.Event{Kind: agent.EventEnd})
}

func (h *designerHarness) brief(call int) string {
	return filepath.Join(h.dir, fmt.Sprintf("brief-%d.md", call))
}

func (h *designerHarness) readBrief(t *testing.T, call int) string {
	t.Helper()
	b, err := os.ReadFile(h.brief(call))
	if err != nil {
		t.Fatalf("brief %d: %v", call, err)
	}
	return string(b)
}

// designResult is a designer's result that ends its turn with drafts.
func designResult(t *testing.T, drafts ...issue.Draft) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"status": "done", "summary": "Designed it.", "commit_subject": "Design the leases",
		"commit_body": "", "need": ledger.Need{}, "drafts": append([]issue.Draft{}, drafts...),
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newDesign is a fixture for design issue 7 whose designer is the fake harness.
func newDesign(t *testing.T, results ...string) (*fixture, *designerHarness) {
	t.Helper()
	return setupDesign(newFiling(t, "kind/design"), results...)
}

func setupDesign(f *fixture, results ...string) (*fixture, *designerHarness) {
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleDesigner] = config.RoleSpec{Profiles: []string{"two/c/low"}, Paths: []string{"docs/**"}}
	f.s.config().Roles[config.RoleDesignReviewer] = f.s.config().Roles[config.RoleReviewer]
	h := &designerHarness{dir: f.t.TempDir(), results: results}
	f.fakeDelivery(h)
	return f, h
}

// runAuthor runs one author attempt on issue 7, as reconcile does.
func (f *fixture) runAuthor() error {
	o, err := f.s.observe(context.Background(), 7)
	if err != nil {
		return err
	}
	return runImplement(f.s, context.Background(), jobOf(o), o, action{kind: actImplement})
}

func (f *fixture) draftComments() []issue.AttemptDrafts {
	f.t.Helper()
	var found []issue.AttemptDrafts
	for _, r := range f.document().Drafts {
		if r.Display.ID != 0 {
			found = append(found, r.Value)
		}
	}
	return found
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func branchPushed(f *fixture) bool {
	return exec.Command("git", "-C", f.repo.Origin, "rev-parse", "--verify", "-q", "refs/heads/"+issue.BranchName(7)).Run() == nil
}

// Reject dropping a draft-only review answer that changes only filing priority,
// keeping the rejection on its new head, or filing the rejected draft. Reject
// marking a designer's fix on a designer-written head as owing code review,
// which takes the next round away from the design reviewer.
func TestDesignDraftOnlyReviewAnswer(t *testing.T) {
	old := issue.Draft{Key: "deliver-leases", Kind: issue.DraftTask, Title: "Implement leases", Body: formBody("Implement the lease design in kindling/.", "Workers get leases.")}
	revised := old
	revised.KindlingChange = true
	f, designer := newDesign(t, designResult(t, old), designResult(t, revised))
	f.addEpic(40)
	f.edit(func(st *ghState) { st.Parent, st.TrackPR = 40, true })
	cfg := f.s.config()
	f.s.setSlots(1)
	cfg.Roles[config.RoleChecker] = cfg.Roles[config.RoleDesignReviewer]
	finding := blockingAt("docs/design.md", 1, issue.GroundDoneWhen, 0)
	finding.Body = "Draft deliver-leases should be marked as changing Kindling."
	rejected := reviewResultJSON(ledger.OutcomeChanges, finding)
	fresh := blockingAt("docs/design.md", 1, issue.GroundDoneWhen, 0)
	fresh.Body = "Draft deliver-leases omits expiry without renewal."
	later := reviewResultJSON(ledger.OutcomeChanges, fresh)
	reviewer := &scriptedReviewer{results: []string{rejected, confirmReview(rejected), later, confirmReview(later)}}
	f.harnesses["one"] = reviewer

	step := func(want actionKind) {
		t.Helper()
		if act := f.next(); act.kind != want {
			t.Fatalf("next = %s (%s), want %s; ledger %q", act.kind, act.reason, want, f.outcomes())
		}
		f.must()
		f.s.jobs.Wait()
	}
	step(actImplement)
	step(actReview)
	first := f.state().PR.Head.SHA
	if answer := f.lastAttempt(config.RoleDesignReviewer); answer.Head != first || answer.Outcome != ledger.OutcomeChanges {
		t.Fatalf("review = %+v, want a rejection on %s", answer, first)
	}
	briefHas(t, reviewer.specs[1].Brief, []string{"Drafts in force", old.Key, `"kindling_change": false`}, nil)
	// The designer needs both the findings and the failed CI jobs on this head.
	f.edit(func(st *ghState) { st.CIConclusion = "failure" })
	step(actImplement)
	briefHas(t, designer.readBrief(t, 2), []string{"## CI failures", "## Review findings", finding.Body, "Drafts in force", old.Key}, nil)
	second := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if second == first || f.repo.Run(f.repo.Origin, "rev-parse", second+"^") != first ||
		f.repo.Run(f.repo.Origin, "rev-parse", second+"^{tree}") != f.repo.Run(f.repo.Origin, "rev-parse", first+"^{tree}") {
		t.Fatalf("draft-only answer %s is not an empty commit on %s", second, first)
	}
	if answer := f.lastAttempt(config.RoleDesigner); answer.Head != second || answer.ContinuesCodeHead {
		t.Errorf("designer attempt = %+v, want head %s with ContinuesCodeHead false", answer, second)
	}
	f.edit(func(st *ghState) { st.CIStatus, st.CIConclusion = "in_progress", "" })
	if act := f.next(); act.kind != actWait {
		t.Fatalf("draft-only head with pending CI = %+v, want wait", act)
	}
	f.edit(func(st *ghState) { st.CIStatus, st.CIConclusion = "completed", "success" })
	step(actReview)
	if answer := f.lastAttempt(config.RoleDesignReviewer); answer.Head != second {
		t.Errorf("design reviewer attempt = %+v, want head %s", answer, second)
	}
	briefHas(t, reviewer.specs[2].Brief, []string{"Drafts in force", old.Key, `"kindling_change": true`}, []string{`"kindling_change": false`})
	reviews := f.postedReviews()
	last := reviews[len(reviews)-1]
	if last.Verdict != ledger.OutcomeApprove || len(last.Findings) != 1 || !last.Findings[0].Capped || last.Findings[0].Draft != nil {
		t.Fatalf("later review = %+v, want approval with a visible follow-up and no review draft", last)
	}
	step(actMerge)
	if st := f.state(); !merged(st) || st.MergedSHA != second {
		t.Fatalf("merge guard = %s, want %s", st.MergedSHA, second)
	}
	f.edit(func(st *ghState) {
		st.PR.State, st.PR.Merged, st.PR.Head.SHA = "closed", true, second
	})
	step(actFileDrafts)
	created := f.created()
	if len(created) != 1 || !strings.Contains(created[0].Body, revised.Body) || f.state().Issue.State != "closed" {
		t.Fatalf("filed %+v, want only the revised draft and the design issue closed", created)
	}
	assertFiledPriority(t, created[0], "p1")
}

// Wrong implementations: drafts that are not recorded, drafts keyed to anything
// but the attempt, and a pull request that closes the design issue.
func TestDesignerResultRecordsDrafts(t *testing.T) {
	epic := schedulerEpic()
	design := issue.Draft{Key: "design-scheduler", Kind: issue.DraftDesign, ParentDraft: 1, Title: "Design the scheduler", Body: formBody("Choose the scheduling policy.", "The policy is documented.")}
	want := []issue.Draft{epic, design}
	f, h := newDesign(t, designResult(t, want...))
	f.addEpic(20)

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	if len(h.schemas) != 1 || strings.Contains(string(h.schemas[0]), `"accepts"`) {
		t.Fatalf("designer received a schema with the retired field: %s", h.schemas)
	}

	var designer *ledger.Attempt
	for _, a := range f.ledger() {
		if a.Role == config.RoleDesigner {
			designer = &a
		}
	}
	if designer == nil || designer.Outcome != ledger.OutcomeDone || designer.Head == "" {
		t.Fatalf("ledger %q, want a done designer attempt that pushed a head", f.outcomes())
	}
	comments := f.draftComments()
	if len(comments) != 1 {
		t.Fatalf("%d drafts comments, want 1", len(comments))
	}
	if !comments[0].Started.Equal(designer.Started) {
		t.Errorf("comment keyed to %v, the attempt started %v", comments[0].Started, designer.Started)
	}
	if got, w := marshal(t, comments[0].Drafts), marshal(t, want); got != w {
		t.Errorf("recorded drafts\n%s\nwant\n%s", got, w)
	}
	if body := f.state().PRBody; !strings.HasSuffix(body, "\n\nKindling-Refs: #7\n") || strings.Contains(body, "Closes #7") {
		t.Errorf("pull request body %q, want a reference that does not close", body)
	}
}

// This rejects recording after the push, abandoning an attempt already staged
// for a push, posting a pending attempt's drafts, and recovery that only checks
// the branch when the PR has already merged.
func TestInterruptedDesignPushSettlesFromGitHub(t *testing.T) {
	for _, tc := range []struct {
		name             string
		land, mergedOnly bool
	}{
		{name: "before the remote write"},
		{name: "after the remote write", land: true},
		{name: "merged PR after branch deletion", land: true, mergedOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := leaseDraft()
			f, h := setupDesign(newSerialFiling(t, "kind/design"), designResult(t, want))
			f.initStore()
			f.addEpic(40)
			f.edit(func(st *ghState) { st.Parent, st.TrackPR = 40, true })
			path := f.interruptPush(tc.land)
			if err := f.runAuthor(); err == nil {
				t.Fatal("interrupted push returned success")
			}
			before := readDocumentAt(t, path, 7)
			a := before.Ledger.Last()
			if a == nil || a.Outcome != ledger.OutcomePushing || a.Head == "" || a.Profile != "two/c/low" {
				t.Fatalf("attempt at the push boundary = %+v", a)
			}
			if writer := before.Ledger.Writer(a.Head); writer == nil || *writer != "two/c/low" {
				t.Fatalf("no recorded writer for the staged head %s", a.Head)
			}
			if len(before.Running) != 0 {
				t.Fatalf("staged push still has running attempts: %+v", before.Running)
			}
			drafts := before.DraftsFor(a.Started)
			if drafts == nil || len(drafts.Drafts) != 1 || drafts.Drafts[0].Key != want.Key {
				t.Fatalf("drafts at the push boundary = %+v", drafts)
			}
			if branchPushed(f) != tc.land || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindDrafts))) != 0 {
				t.Fatalf("unexpected branch or draft display after the interrupted push")
			}

			markMerged := func() {
				f.edit(func(st *ghState) {
					pr := &github.PR{Number: 70, State: "closed", Merged: true}
					pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), a.Head
					st.PR = pr
				})
			}
			if tc.land && f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)) != a.Head {
				t.Fatal("remote ref differs from the staged head")
			}
			if tc.mergedOnly {
				markMerged()
				f.repo.Run(f.repo.Origin, "branch", "-D", issue.BranchName(7))
			} else if !tc.land {
				f.edit(func(st *ghState) {
					st.Blockers = []github.Issue{{Number: 40, State: "open"}}
				})
			}

			f.reopenStore()
			f.must()
			if tc.land && !tc.mergedOnly {
				if pr := f.state().PR; pr == nil || pr.Head.SHA != a.Head {
					t.Fatalf("recovery did not open a pull request at the settled head: %+v", pr)
				}
				markMerged()
			}
			f.must()
			f.must()
			if h.calls != 1 {
				t.Fatalf("author ran %d times", h.calls)
			}
			got := f.lastAttempt(config.RoleDesigner)
			posted := len(f.commentsOn(7, issue.MarkerPrefix(issue.KindDrafts)))
			filed := f.created()
			if tc.land {
				if got.Outcome != ledger.OutcomeDone || strings.Contains(f.outcomes(), ledger.OutcomePushFailed) || posted != 1 || len(filed) != 1 ||
					filed[0].Title != want.Title || f.state().Issue.State != "closed" {
					t.Fatalf("landed push settled as %s with %d displays, filed %+v, issue %s",
						got.Outcome, posted, filed, f.state().Issue.State)
				}
			} else if got.Outcome != ledger.OutcomePushFailed || got.Head != a.Head || posted != 0 ||
				len(filed) != 0 || f.state().Issue.State != "open" {
				t.Fatalf("missed push settled as %+v with %d displays, filed %+v, issue %s",
					got, posted, filed, f.state().Issue.State)
			}
		})
	}
}

// Reject substituting an older design's drafts and repeating an escalation
// after the source issue closes early or an Action needed write is interrupted.
func TestUnrecordedMergedDesignDoesNotFileEarlierDrafts(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		t.Run(state, func(t *testing.T) {
			f := newFiling(t, "kind/design")
			a := designDone("older")
			a.Started = time.Now()
			mergedDesign(f, a)
			f.postDrafts(a.Started, leaseDraft())
			f.seed(func(d *issue.Document) { d.Ledger.Writers = map[string]string{"h1": "two/c/low"} })

			pass := f.must
			if state == "closed" {
				f.closeBeforeFiling()
				pass = func() {
					if err := f.reconcileRecovery(); err != nil {
						t.Fatal(err)
					}
				}
				f.edit(func(st *ghState) { st.FailOn = "POST issues/7/labels" })
				if err := f.reconcileRecovery(); err == nil || len(f.statements()) != 1 {
					t.Fatal("expected a posted statement and an interrupted label write")
				}
			}
			pass()
			before := len(f.state().Writes)
			pass()
			statements := f.statements()
			assertHeld(t, f)
			if len(f.created()) != 0 || len(statements) != 1 ||
				!strings.Contains(statements[0], "Pull request: #70") ||
				!strings.Contains(statements[0], "missing from the store") ||
				f.state().Issue.State != state ||
				len(f.state().Writes) != before {
				t.Fatalf("unrecorded design merge: writes %q, ledger %q, statements %q", f.state().Writes, f.outcomes(), statements)
			}
		})
	}
}

// Wrong implementation: validating the drafts only when filing, after the
// design has merged, so that a design whose drafts cannot be filed is pushed.
func TestUnfileableDraftsGoBackToTheDesigner(t *testing.T) {
	for _, tt := range []struct {
		rounds  int
		outcome string
	}{{3, ledger.OutcomeNoProgress}, {1, ledger.OutcomeChecksFailed}} {
		t.Run(tt.outcome, func(t *testing.T) {
			bad := leaseDraft()
			bad.BlockedBy = []int{30}
			f, h := newDesign(t, designResult(t, bad))
			f.s.config().Limits.Rounds = tt.rounds
			f.add(github.Issue{Number: 30, Title: "Already done", State: "closed"})

			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}

			if tt.rounds > 1 {
				if second := h.readBrief(t, 2); !strings.Contains(second, "Your result's drafts cannot be filed") || !strings.Contains(second, "#30 is not an open issue") {
					t.Errorf("the second brief does not carry the refusal:\n%s", second)
				}
			}
			if first := h.readBrief(t, 1); strings.Contains(first, "cannot be filed") {
				t.Errorf("the first brief carries a refusal:\n%s", first)
			}
			if last := f.ledger()[len(f.ledger())-1]; last.Outcome != tt.outcome || last.Head != "" {
				t.Errorf("last attempt %+v, want %s without a head", last, tt.outcome)
			}
			if branchPushed(f) || f.writes("POST pulls") != 0 || len(f.draftComments()) != 0 {
				t.Errorf("pushed %v, writes %q, drafts comments %d; want nothing", branchPushed(f), f.state().Writes, len(f.draftComments()))
			}
		})
	}

	t.Run("a comment that cannot hold the drafts", func(t *testing.T) {
		f, _ := newDesign(t, "")
		long := leaseDraft()
		long.Body = formBody(strings.Repeat("x", 70000), "it fits.")

		report, err := f.s.CheckResultDrafts(context.Background(), 7, config.RoleDesigner, []issue.Draft{long}, 20, nil)
		if err != nil || !strings.Contains(report, "65536") || !strings.Contains(report, "bodies or workflows") {
			t.Errorf("report %q, err %v; want one naming 65536 and bodies or workflows", report, err)
		}

		// Reject excluding workflows from the recorded size or the refusal.
		var drafts []issue.Draft
		for i := 1; i <= 5; i++ {
			d := named(leaseDraft(), fmt.Sprintf("lease-parser-%d", i), fmt.Sprintf("Parse lease file %d", i))
			d.Workflow = &roles.OperatorWorkflow{
				Start:    "A lease file on disk.",
				Commands: "echo " + strings.Repeat("x", 15000),
				Progress: "The command prints its output.",
				Errors:   "Rerun if interrupted.",
				End:      "The command has completed.",
			}
			drafts = append(drafts, d)
		}
		report, err = f.s.CheckResultDrafts(context.Background(), 7, config.RoleDesigner, drafts, 20, nil)
		if err != nil || !strings.Contains(report, "65536") || !strings.Contains(report, "bodies or workflows") {
			t.Errorf("workflow report %q, err %v; want one naming 65536 and bodies or workflows", report, err)
		}

		if report, err := f.s.CheckResultDrafts(context.Background(), 7, config.RoleDesigner, []issue.Draft{leaseDraft()}, 20, nil); report != "" || err != nil {
			t.Errorf("fileable drafts: report %q, err %v", report, err)
		}
	})
}

// mergedDesign makes issue 7 a design under epic 40 whose pull request merged,
// after the given designer attempts.
func mergedDesign(f *fixture, attempts ...ledger.Attempt) {
	f.t.Helper()
	f.addEpic(40)
	f.edit(func(st *ghState) {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), "h1"
		st.PR, st.Parent = pr, 40
	})
	f.record(attempts...)
}

func (f *fixture) postDrafts(started time.Time, drafts ...issue.Draft) {
	f.t.Helper()
	value := issue.AttemptDrafts{Started: started, Drafts: drafts}
	shown := issue.Display{Destination: 7, Marker: issue.KeyMarker(issue.KindDrafts, ledger.TimeKey(started)), Body: issue.RenderDrafts(config.RoleDesigner, value)}
	f.edit(func(st *ghState) { shown.SetAddress(st.comment(7, "me", shown.Text())) })
	f.seed(func(d *issue.Document) {
		d.Drafts = append(d.Drafts, issue.DisplayRecord[issue.AttemptDrafts]{Value: value, Display: shown})
	})
}

// fourDrafts is a design to settle and three tasks, the first two waiting on it.
func fourDrafts() []issue.Draft {
	format := issue.Draft{Key: "decide-format", Title: "Choose the lease format", Kind: issue.DraftDesign, Body: formBody("Decide between a line format and a binary format for stored leases.", "the choice and its reason are in a design.")}
	encode := named(leaseDraft(), "encode", "Encode the leases")
	decode := named(tableDraft(), "decode", "Decode the leases")
	encode.After, decode.After = []int{1}, []int{1}
	return []issue.Draft{format, encode, decode, budgetDraft()}
}

func named(d issue.Draft, key, title string) issue.Draft {
	d.Key, d.Title = key, title
	return d
}

// Wrong implementations: filing sub-issues of the design issue, filing the
// drafts of an earlier attempt, and linking nothing. The fixture never ran the
// designer, so the drafts also survive a restart.
func TestMergedDesignFilesDraftsAsSiblings(t *testing.T) {
	f := newFiling(t, "kind/design")
	s0, s1 := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC), time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	a0, a1 := designDone("h0"), designDone("h1")
	a0.Started, a1.Started = s0, s1
	mergedDesign(f, a0, a1)
	stale := issue.Draft{Key: "stale-thing", Title: "Remove the obsolete cache", Kind: issue.DraftTask, Body: formBody("Delete the cache that nothing reads.", "no cache remains.")}
	f.postDrafts(s0, stale)
	f.postDrafts(s1, fourDrafts()...)

	f.must()

	created := f.created()
	if len(created) != 4 {
		t.Fatalf("%d issues filed: %+v", len(created), created)
	}
	for _, i := range created {
		o, err := issue.OriginOf(i, f.s.trusts)
		if err != nil || o == nil || o.For != 7 {
			t.Errorf("#%d origin %+v, %v; want one for #7", i.Number, o, err)
		}
		if i.Title == stale.Title {
			t.Errorf("#%d files the drafts of an earlier attempt", i.Number)
		}
		if p := f.parentOf(i.Number); p != 40 {
			t.Errorf("#%d has parent %d, want the design issue's parent 40", i.Number, p)
		}
	}
	st := f.state()
	if got := st.Edges[101]; !slices.Equal(got, []int{100}) {
		t.Errorf("#101 blocked by %v, want #100", got)
	}
	if got := st.Edges[102]; !slices.Equal(got, []int{100}) {
		t.Errorf("#102 blocked by %v, want #100", got)
	}
	if got := st.Edges[103]; len(got) != 0 {
		t.Errorf("#103 blocked by %v, want nothing", got)
	}
	if st.Issue.State != "closed" || st.Issue.StateReason != "completed" {
		t.Errorf("design issue is %s (%s), want closed as completed", st.Issue.State, st.Issue.StateReason)
	}
	closing := f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))
	if len(closing) != 1 {
		t.Fatalf("%d closing comments, want 1", len(closing))
	}
	for _, n := range []string{"#100", "#101", "#102", "#103"} {
		if !strings.Contains(closing[0], n) {
			t.Errorf("closing comment does not name %s:\n%s", n, closing[0])
		}
	}
}

// Wrong implementations: filing before the merge, refusing a prerequisite
// completed after the merge, closing without reading back a write, and filing
// or closing twice.
func TestDesignStaysOpenUntilDraftsAreReadBack(t *testing.T) {
	f := newFiling(t, "kind/design")
	head := f.approvedPR(write(t, "docs/design.md"))
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	attempt := designDone(head)
	attempt.Started = started
	f.add(github.Issue{Number: 27})
	f.addEpic(40)
	f.edit(func(st *ghState) { st.Parent = 40 })
	f.record(attempt)
	drafts := fourDrafts()
	drafts[1].BlockedBy = []int{27}
	f.postDrafts(started, drafts...)

	f.must() // the open pull request is merged by the queue, not filed from
	if f.writes("POST issues") != 0 {
		t.Fatalf("filed before the merge: %q", f.state().Writes)
	}

	f.edit(func(st *ghState) { st.PR.State, st.PR.Merged, st.HideParent = "closed", true, 40 })
	f.edit(func(st *ghState) {
		st.update(27, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
	})
	if err := f.reconcile(); err == nil {
		t.Fatal("reconcile succeeded though no parent could be read back")
	}
	if f.state().Issue.State != "open" || f.writes("PATCH issues/7") != 0 || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))) != 0 {
		t.Fatalf("closed on an unread write: state %s, writes %q", f.state().Issue.State, f.state().Writes)
	}

	f.edit(func(st *ghState) { st.HideParent = 0 })
	f.must()
	if st := f.state(); st.Issue.State != "closed" || st.Issue.StateReason != "completed" {
		t.Fatalf("design issue is %s (%s), want closed as completed; writes %q", st.Issue.State, st.Issue.StateReason, st.Writes)
	}

	f.must()
	f.must()
	if got := f.writes("POST issues"); got != 4 {
		t.Errorf("%d issues created, want 4", got)
	}
	if got := f.writes("PATCH issues/7"); got != 1 {
		t.Errorf("%d close writes, want 1", got)
	}
	if got := len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))); got != 1 {
		t.Errorf("%d closing comments, want 1", got)
	}
}

// Wrong implementation: treating a missing comment as no drafts, which would
// close the issue and drop the work.
func TestMissingDraftsMakeTheDesignActionNeeded(t *testing.T) {
	f := newFiling(t, "kind/design")
	a := designDone("h1")
	a.Started = time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	mergedDesign(f, a)

	f.must()
	f.must()

	assertHeld(t, f)
	if len(f.statements()) != 1 {
		t.Errorf("%d statements, labels %q; want one statement and the label", len(f.statements()), f.labels())
	}
	if f.state().Issue.State != "open" || f.writes("POST issues") != 0 {
		t.Errorf("state %s, writes %q; want the issue open and nothing filed", f.state().Issue.State, f.state().Writes)
	}
}

// Wrong implementation: a later designer attempt that is not shown the drafts
// its result replaces, which drops them, or one that shows them on every issue.
func TestDesignFixBriefCarriesDraftsInForce(t *testing.T) {
	f := newFiling(t)
	design := observed{
		Snapshot: issue.Snapshot{
			Author: config.RoleDesigner,
			Issue:  openIssue(),
			PR:     openPR("h1", false),
			Drafts: &issue.AttemptDrafts{Drafts: []issue.Draft{named(leaseDraft(), "lease-parser", "Parse"), named(tableDraft(), "status-table", "Render")}},
		},
	}
	fix := &issue.Fix{Head: "h1", Asked: true}

	brief, err := f.s.ImplementBrief(context.Background(), design.Snapshot, fix)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Drafts in force", `"key": "lease-parser"`, `"key": "status-table"`, "replace these whole"} {
		if !strings.Contains(brief, want) {
			t.Errorf("design brief lacks %q:\n%s", want, brief)
		}
	}

	ordinary := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", false)}}
	if brief, err := f.s.ImplementBrief(context.Background(), ordinary.Snapshot, fix); err != nil || strings.Contains(brief, "Drafts in force") {
		t.Errorf("implementer brief: err %v, drafts section %v", err, strings.Contains(brief, "Drafts in force"))
	}
}

// Reject showing only the direct blocker, all its ancestors, or the chain in
// reverse. Both review roles need the evidence, even when a missing graph,
// closed blocker or cycle makes a chain unavailable.
func TestDesignReviewBriefsShowOpenBlockerChains(t *testing.T) {
	const section = "## Open blocker chains"
	for _, tt := range []struct {
		name        string
		blockedBy   []int
		issues      []github.Issue
		edges       map[int][]int
		foreign     map[int][]github.Issue
		withoutPoll bool
		present     []string
		absent      []string
	}{
		{
			name: "longest chain in work order", blockedBy: []int{20, 19, 20},
			issues: []github.Issue{
				{Number: 19, Title: "Direct prerequisite"},
				{Number: 20, Title: "Publish leases"},
				{Number: 21, Title: "Track leases"},
				{Number: 22, Title: "Write lease docs"},
				{Number: 23, Title: "Store leases"},
			},
			edges:   map[int][]int{20: {21, 22}, 21: {23}},
			present: []string{"### Blocker #20\n\n1. #23 Store leases\n2. #21 Track leases\n3. #20 Publish leases\n\n### Blocker #19\n\n1. #19 Direct prerequisite\n"},
			absent:  []string{"Write lease docs", "Direct prerequisite\n\n### Blocker #20"},
		},
		{
			name: "closed blocker", blockedBy: []int{20},
			issues: []github.Issue{
				{Number: 20, Title: "Closed prerequisite", State: "closed"},
				{Number: 21, Title: "Former prerequisite"},
			},
			edges:   map[int][]int{20: {21}},
			present: []string{"### Blocker #20", "no chain is shown"},
			absent:  []string{"Closed prerequisite", "Former prerequisite", "\n1. #"},
		},
		{
			name: "missing graph", blockedBy: []int{20}, withoutPoll: true,
			present: []string{"No complete issue graph has been published", "review continues without chains"},
			absent:  []string{"### Blocker", "\n1. #"},
		},
		{
			name: "cycle", blockedBy: []int{20, 21},
			issues: []github.Issue{{Number: 20, Title: "Index leases"}, {Number: 21, Title: "List leases"}},
			edges:  map[int][]int{20: {21}, 21: {20}},
			present: []string{
				"### Blocker #20\n\nA dependency cycle prevents a chain",
				"### Blocker #21\n\nA dependency cycle prevents a chain",
				"#20 waits for #21; #21 waits for #20",
			},
			absent: []string{"\n1. #", "Index leases", "List leases"},
		},
		{
			name: "unadmitted title", blockedBy: []int{20},
			issues: []github.Issue{
				{Number: 20, Title: "Publish leases"},
				{Number: 21, Title: "Withheld title", User: github.User{Login: "outsider"}},
				{Number: 23, Title: "Store leases"},
			},
			edges:   map[int][]int{20: {21}, 21: {23}},
			present: []string{"1. #23 Store leases\n2. #21 (its text is not passed on)\n3. #20 Publish leases\n"},
			absent:  []string{"Withheld title"},
		},
		{
			name: "external blocker shares a number", blockedBy: []int{20},
			issues: []github.Issue{{Number: 20, Title: "Local prerequisite"}},
			foreign: map[int][]github.Issue{20: {{
				Number: 20, ID: 9999, Title: "External prerequisite", State: "open",
				RepositoryURL: "https://api.github.com/repos/other/repo", User: github.User{Login: "me"},
			}}},
			present: []string{"1. other/repo#20 External prerequisite\n2. #20 Local prerequisite\n"},
		},
		{name: "no links", absent: []string{section}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			ctx := context.Background()
			for _, ghIssue := range tt.issues {
				f.add(ghIssue)
			}
			if !tt.withoutPoll {
				f.edit(func(st *ghState) {
					st.ListGraph = true
					st.Edges = tt.edges
					st.ForeignBlockers = tt.foreign
				})
				f.s.resync(ctx)
			}

			task := named(leaseDraft(), "renew-leases", "Renew leases")
			task.BlockedBy = tt.blockedBy
			o := observed{
				Snapshot: issue.Snapshot{
					Author: config.RoleDesigner,
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					Drafts: &issue.AttemptDrafts{Drafts: []issue.Draft{task}},
				},
			}
			present := append([]string{`"key": "renew-leases"`}, tt.present...)
			if len(tt.blockedBy) > 0 {
				present = append(present, section)
			}
			finder, checker := briefs(t, f, f.s, o.Snapshot)
			t.Run("reviewer", func(t *testing.T) { briefHas(t, finder, present, tt.absent) })
			t.Run("checker", func(t *testing.T) { briefHas(t, checker, present, tt.absent) })
		})
	}
}

// Wrong implementations: linking the task to the new design issue, which
// releases it when the design merges and before the work is built, and filing
// the new design issue under the outer epic instead of
// the new one.
func TestTaskWaitsOnTheEpicNotItsDesign(t *testing.T) {
	t.Run("filing", func(t *testing.T) {
		f := newFiling(t, "kind/design")
		started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
		a := designDone("h1")
		a.Started = started
		mergedDesign(f, a)
		f.addEpic(41)
		epic := issue.Draft{Key: "lease-storage", Title: "Deliver durable lease storage", Kind: issue.DraftEpic, Parent: 41, Body: formBody("Leases survive a restart of the control plane.", "a restarted control plane reads back every lease it held.")}
		design := issue.Draft{Key: "decide-storage", Title: "Choose where leases are stored", Kind: issue.DraftDesign, ParentDraft: 1, Body: formBody("Decide between a file and a table for stored leases.", "the choice and its reason are in a design.")}
		task := issue.Draft{Key: "renew-leases", Title: "Renew leases before they expire", Kind: issue.DraftTask, After: []int{1}, Body: formBody("Extend a lease that its holder still uses.", "a used lease is extended before it expires.")}
		f.postDrafts(started, epic, design, task)

		f.must()

		const e, d, tk = 100, 101, 102
		for child, parent := range map[int]int{e: 41, d: e, tk: 40} {
			if got := f.parentOf(child); got != parent {
				t.Errorf("#%d has parent %d, want %d", child, got, parent)
			}
		}
		st := f.state()
		if got := st.Edges[tk]; !slices.Equal(got, []int{e}) {
			t.Errorf("task #%d blocked by %v, want only the epic #%d", tk, got, e)
		}
		if len(st.Edges) != 1 {
			t.Errorf("unexpected dependency links: %v", st.Edges)
		}
		if st.Issue.State != "closed" {
			t.Errorf("design issue is %s, want closed", st.Issue.State)
		}
	})

	// The task as filed waits on the epic until it closes; the epic closes only
	// once its sub-issues have.
	t.Run("waiting", func(t *testing.T) {
		f := newFixture(t, "kind/task")
		epic := github.Issue{Number: 100, Title: "Deliver durable lease storage", State: "open", Type: typed(issue.TypeEpic), SubIssues: github.SubIssuesSummary{Total: 1}}
		blockedBy := func(i github.Issue) { f.edit(func(st *ghState) { st.Blockers = []github.Issue{i} }) }

		blockedBy(epic) // whatever has closed under it, the epic has not
		if act := f.next(); act.kind != actWait || !strings.Contains(act.reason, "#100") {
			t.Errorf("with the epic open: %v %q, want a wait on #100", act.kind, act.reason)
		}

		epic.State = "closed"
		blockedBy(epic)
		if act := f.next(); act.kind != actPlan {
			t.Errorf("with the epic closed: %v %q, want a plan", act.kind, act.reason)
		}
	})
}

// Reject treating an old accepting draft as ordinary work or using its old
// indexes in the shortened set. An interrupted filing also has to retain its
// surviving origin binding and release the old reservation after replay.
func TestRetiredAcceptanceDraftsDoNotFileOnReplay(t *testing.T) {
	f := newFiling(t, "kind/design")
	started := time.Now().UTC()
	a := designDone("h1")
	a.Started = started
	mergedDesign(f, a)
	f.addEpic(20)

	epic := schedulerEpic()
	retired := underEpic(leaseDraft())
	nested := issue.Draft{Key: "storage", Title: "Durable records", Kind: issue.DraftEpic, ParentDraft: 1, Body: formBody("Persist the records.", "Records survive restart.")}
	design := issue.Draft{Key: "format", Title: "Choose the storage format", Kind: issue.DraftDesign, ParentDraft: 3, Body: formBody("Choose a format for durable records.", "The format is decided.")}
	task := budgetDraft()
	task.After = []int{2, 3, 4}

	// Seed the version-6 representation itself, bypassing the current decoder.
	doc, err := f.s.store.Load(7)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(marshal(t, doc)), &raw); err != nil {
		t.Fatal(err)
	}
	var oldDraft map[string]any
	if err := json.Unmarshal([]byte(marshal(t, retired)), &oldDraft); err != nil {
		t.Fatal(err)
	}
	oldDraft["accepts"] = true
	raw["drafts"] = []map[string]any{{
		"value": map[string]any{
			"started": started,
			"drafts":  []any{epic, oldDraft, nested, design, task},
		},
	}}
	if _, err := f.database().Exec("UPDATE issues SET document = ? WHERE number = 7", marshal(t, raw)); err != nil {
		t.Fatal(err)
	}
	marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: 7, Key: epic.Key})
	if err != nil {
		t.Fatal(err)
	}
	f.add(github.Issue{Number: 60, Title: epic.Title, Body: epic.Body + "\n" + marker, Type: typed(issue.TypeEpic)})
	old := store.Batch{Source: 7, Home: 7, Key: "format,lease-parser,retry-budget,scheduler,storage"}
	if err := f.s.store.RegisterFiling(old, []store.Endpoint{
		{Number: 20, Epic: true}, {Key: epic.Key, Number: 60, Epic: true}, {Key: retired.Key},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.database().Exec("PRAGMA user_version = 6"); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	f.reopenStore()

	// Inspect the surviving binding before filing, which must survive even
	// when the tracker has yet to list the issue.
	current := store.Batch{Source: 7, Home: 7, Key: "format,retry-budget,scheduler,storage"}
	if bindings, err := f.s.store.FilingBindings(current); err != nil || bindings[epic.Key] != 60 {
		t.Fatalf("surviving bindings = %v, %v", bindings, err)
	}
	doc, err = f.s.store.Load(7)
	if err != nil {
		t.Fatal(err)
	}
	if kept := doc.DraftsFor(started); kept == nil || len(kept.Drafts) != 4 ||
		kept.Drafts[2].ParentDraft != 2 || !slices.Equal(kept.Drafts[3].After, []int{2, 3}) {
		t.Fatalf("unexpected surviving drafts: %+v", kept)
	}

	f.must()
	st := f.state()
	if len(f.created()) != 3 || st.Issue.State != "closed" {
		t.Fatalf("filing created %d issues and left source %s: %v", len(f.created()), st.Issue.State, st.Writes)
	}
	if f.parentOf(60) != 20 || f.parentOf(100) != 60 || f.parentOf(101) != 100 || f.parentOf(102) != 40 {
		t.Errorf("unexpected parent placements: %v", st.Parents)
	}
	if !slices.Equal(slices.Sorted(slices.Values(st.Edges[102])), []int{100, 101}) || len(st.Edges) != 1 {
		t.Errorf("unexpected dependency links: %v", st.Edges)
	}
	for _, n := range []int{7, 20, 60, 100, 101, 102} {
		if pending, err := f.s.store.PendingFiling(n); err != nil || pending {
			t.Errorf("#%d still reserved after filing: %t, %v", n, pending, err)
		}
	}
}
