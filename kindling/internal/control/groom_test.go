package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
	"github.com/katl-dev/orchestrator/kindling/internal/tracker"
)

// fakeHarness ends each run with the next of its results.
type fakeHarness struct {
	t                 *testing.T
	results           []string
	specs             []agent.Spec
	boxes             []sandbox.Box
	inputs            []int64
	unavailableResume bool
}

func (h *fakeHarness) Name() string { return "fake" }

func (h *fakeHarness) Capabilities() agent.Capabilities { return agent.Capabilities{Resume: true} }

func (h *fakeHarness) Prepare(s agent.Spec) (agent.Launch, error) {
	h.specs = append(h.specs, s)
	if h.unavailableResume && s.Resume != "" {
		return agent.Launch{}, fmt.Errorf("session %s is unavailable", s.Resume)
	}
	return agent.Launch{Argv: []string{"true"}}, nil
}

func (h *fakeHarness) Decode(_ io.Reader, emit func(agent.Event) error) error {
	if len(h.results) == 0 {
		h.t.Error("the harness was run more often than the test expects")
		return emit(agent.Event{Kind: agent.EventEnd, Failed: true})
	}
	result := h.results[0]
	h.results = h.results[1:]
	if len(h.inputs) > 0 {
		if err := emit(agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{Input: h.inputs[0]}}); err != nil {
			return err
		}
		h.inputs = h.inputs[1:]
	}
	for _, e := range []agent.Event{
		{Kind: agent.EventSession, Session: "s1"},
		{Kind: agent.EventResult, Result: json.RawMessage(result)},
		{Kind: agent.EventEnd},
	} {
		if err := emit(e); err != nil {
			return err
		}
	}
	return nil
}

type groomFixture struct {
	*fixture
	h *fakeHarness
}

// newGroomFixture makes issue 7 a groom issue, with open issues numbered as
// given beside it.
func newGroomFixture(t *testing.T, others ...int) *groomFixture {
	t.Helper()
	f := &groomFixture{fixture: newFixture(t), h: &fakeHarness{t: t}}
	f.repo.commit("main", map[string]string{"docs/design/x.md": "# X\n\n## Plan\n"}, "design")
	f.edit(func(st *ghState) {
		st.Issue = github.Issue{
			ID: 7000, Number: 7, State: "open", User: github.User{Login: "me"},
			Body:   "Groom it.\n\n**Design:** `docs/design/x.md#plan`\n",
			Labels: []github.Label{{Name: "kind/groom"}},
		}
		for _, n := range others {
			st.Others = append(st.Others, github.Issue{ID: int64(n) * 1000, Number: n, State: "open", User: github.User{Login: "me"}})
		}
		st.ServeList = true
	})
	f.configure()
	return f
}

// configure sets up the fixture's Kindling to run the fake harness.
func (f *groomFixture) configure() {
	f.t.Helper()
	cfg := f.s.cfg
	cfg.Issues = config.Issues{Labels: []string{"kind/task"}, Exclude: []string{"kindling/skip"}, DesignLabel: "kind/design", GroomLabel: "kind/groom"}
	cfg.Limits.GroomDrafts, cfg.Limits.AttemptTimeout = 20, config.Duration{Duration: time.Minute}
	cfg.Roles = map[string]config.RoleSpec{config.RoleGroomer: {Profiles: []string{"fake/m/low"}}}
	cfg.Models = map[string]config.Model{"fake/m": {ID: "m", Price: agent.Price{Input: 1e6}}}
	f.s.harnesses = map[string]agent.Harness{"fake": f.h}
	cfg.Slots = 1
	f.s.loadEnv = func(context.Context, string) (sandbox.Env, error) { return sandbox.Env{ID: "e"}, nil }
	f.s.command = func(ctx context.Context, b sandbox.Box, _ []string) (*exec.Cmd, error) {
		f.h.boxes = append(f.h.boxes, b)
		return exec.CommandContext(ctx, "true"), nil
	}
	server, err := tracker.Start(f.s.gh, f.s.render, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = server.Close() })
	f.s.tracker = server
}

// restart replaces Kindling with a new one on the same GitHub and state folder.
func (f *groomFixture) restart() {
	f.t.Helper()
	old := f.s
	f.s = New(old.cfg, old.gh, nil, old.log)
	f.s.ws, f.s.self, f.s.authors, f.s.defaultBranch = old.ws, old.self, old.authors, old.defaultBranch
	f.configure()
}

// step reconciles the groom issue and waits for any job it started.
func (f *groomFixture) step() error {
	f.t.Helper()
	err := f.reconcile()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		f.s.mu.Lock()
		n := len(f.s.running)
		f.s.mu.Unlock()
		if n == 0 {
			return err
		}
		if time.Now().After(deadline) {
			f.t.Fatal("the job did not end")
		}
	}
}

func (f *groomFixture) mustStep() {
	f.t.Helper()
	if err := f.step(); err != nil {
		f.t.Fatal(err)
	}
}

func draft(title string) groomDraft {
	return groomDraft{
		Title: title, Kind: draftTask, Areas: []string{"area/x"},
		Body:  "Build it.\n\n**Done when:** a test shows it.\n\n**Design:** `docs/design/x.md`\n\n**Depends on:** nothing.\n",
		After: []int{}, BlockedBy: []int{}, Blocks: []int{},
	}
}

func groomed(t *testing.T, drafts []groomDraft, notes ...groomNote) string {
	t.Helper()
	b, err := json.Marshal(groomResult{
		Drafts: append([]groomDraft{}, drafts...), Notes: append([]groomNote{}, notes...), Summary: "Nothing is built.",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (f *groomFixture) commentsWith(n int, text string) []string {
	var found []string
	for _, c := range f.state().Comments[n] {
		if strings.Contains(c.Body, text) {
			found = append(found, c.Body)
		}
	}
	return found
}

func (f *groomFixture) created() []github.Issue {
	var created []github.Issue
	for _, i := range f.state().Others {
		if i.Number >= 100 {
			created = append(created, i)
		}
	}
	return created
}

// Wrong implementations: selecting groom issues only with the task labels,
// starting one past its blockers, or sending it through planning and delivery.
func TestGroomIssueRunsOnlyTheGroomer(t *testing.T) {
	f := newGroomFixture(t, 8, 9, 10)
	f.edit(func(st *ghState) {
		st.Edges = map[int][]int{7: {8}}
		st.find(9).Labels = []github.Label{{Name: "kind/groom"}, {Name: "kindling/skip"}}
		st.find(10).Labels = []github.Label{{Name: "kind/groom"}}
		st.find(10).User.Login = "outsider"
	})
	f.s.resync(context.Background())
	f.mustStep()
	if len(f.s.queue.items) != 0 || len(f.h.specs) != 0 {
		t.Fatalf("a blocked groom issue: queued %v, %d launches", f.s.queue.items, len(f.h.specs))
	}

	f.edit(func(st *ghState) { st.find(8).State = "closed" })
	f.s.resync(context.Background())
	if !slices.Equal(f.s.queue.items, []int{7}) {
		t.Fatalf("queued %v, want only the admitted groom issue", f.s.queue.items)
	}
	f.h.results = []string{groomed(t, nil)}
	f.mustStep()
	f.mustStep()

	if len(f.h.specs) != 1 {
		t.Fatalf("%d launches", len(f.h.specs))
	}
	spec, box := f.h.specs[0], f.h.boxes[0]
	if spec.Web || spec.MCP == nil || box.WorkWrite || string(spec.ResultSchema) != string(groomerSchema) {
		t.Errorf("web %v, tracker %v, writable %v", spec.Web, spec.MCP != nil, box.WorkWrite)
	}
	if !strings.Contains(spec.Brief, "docs/design/x.md#plan") {
		t.Errorf("brief:\n%s", spec.Brief)
	}
	if f.outcomes() != "drafted" || f.ledger()[0].Role != config.RoleGroomer || f.state().Issue.State != "closed" {
		t.Errorf("ledger %q, issue %s", f.outcomes(), f.state().Issue.State)
	}
	if slices.Contains(f.state().Writes, "POST pulls") {
		t.Errorf("opened a pull request: %q", f.state().Writes)
	}
}

// Wrong implementations: running the model again after a crash, filing a draft
// twice, keeping a large result in one comment, or starting a draft before the
// batch has its links.
func TestGroomFilingSurvivesARestart(t *testing.T) {
	f := newGroomFixture(t)
	var drafts []groomDraft
	for k := range 20 {
		d := draft(fmt.Sprintf("Draft %d", k+1))
		d.Body += strings.Repeat("x", maxProse-len(d.Body))
		drafts = append(drafts, d)
	}
	drafts[1].After = []int{1}
	f.h.results = []string{groomed(t, drafts)}
	f.mustStep()
	if n := len(f.commentsWith(7, markerPrefix(kindPart))); n < 2 {
		t.Fatalf("the result is in %d comments", n)
	}

	f.edit(func(st *ghState) { st.FailOn, st.Lost = "POST issues", true })
	if err := f.step(); err == nil {
		t.Fatal("the lost response did not fail the pass")
	}
	o, err := f.s.observe(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if act := derive(o, f.s.cfg.Limits); act.kind != actWait {
		t.Errorf("a draft of an unfinished batch: %v %q", act.kind, act.reason)
	}

	f.restart()
	f.s.resync(context.Background())
	f.mustStep()

	created := f.created()
	if len(created) != 20 || len(f.h.specs) != 1 {
		t.Fatalf("%d issues, %d groomer runs", len(created), len(f.h.specs))
	}
	for k, i := range created {
		from, err := f.s.originOf(i)
		if err != nil || from == nil || from.For != 7 || from.Index != k+1 || i.Title != drafts[k].Title {
			t.Errorf("issue %d %q has origin %+v, %v", i.Number, i.Title, from, err)
		}
		for _, l := range []string{"kind/task", "area/x"} {
			if !i.HasLabel(l) {
				t.Errorf("issue %d lacks %s", i.Number, l)
			}
		}
	}
	if got := f.state().Edges[101]; !slices.Equal(got, []int{100}) {
		t.Errorf("draft 2 is blocked by %v", got)
	}
	o, err = f.s.observe(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if o.filing != 0 || o.spawned {
		t.Errorf("after the batch closed: filing %d, spawned %v", o.filing, o.spawned)
	}
}

// Wrong implementations: reversing a link, removing one, or checking only
// the first link before posting notes or closing.
func TestGroomLinksAreReadBackBeforeClosing(t *testing.T) {
	f := newGroomFixture(t, 8, 9, 11)
	first, second := draft("First"), draft("Second")
	first.BlockedBy = []int{8}
	second.After, second.Blocks = []int{1}, []int{9}
	f.h.results = []string{groomed(t, []groomDraft{first, second}, groomNote{Issue: 8, Body: "Differs."})}
	f.mustStep()
	f.edit(func(st *ghState) { st.Edges, st.HideEdges = map[int][]int{9: {11}}, 9 })

	if err := f.step(); err == nil {
		t.Fatal("links that are not read back passed")
	}
	pending := f.state()
	if !slices.Equal(pending.Edges[100], []int{8}) || !slices.Equal(pending.Edges[101], []int{100}) ||
		!slices.Equal(pending.Edges[9], []int{11}) || !slices.Equal(pending.Hidden[9], []int{101}) {
		t.Fatalf("visible edges %v, hidden edges %v", pending.Edges, pending.Hidden)
	}
	if len(f.commentsWith(8, "Differs.")) != 0 || len(f.commentsWith(7, "**Groomed.**")) != 0 || pending.Issue.State != "open" {
		t.Fatalf("went on without the final link: %q", pending.Writes)
	}

	f.edit(func(st *ghState) {
		st.HideEdges = 0
		for n, blockers := range st.Hidden {
			st.Edges[n] = append(st.Edges[n], blockers...)
		}
	})
	f.mustStep()
	st := f.state()
	// 100 and 101 are the drafts.
	for n, want := range map[int][]int{100: {8}, 101: {100}, 9: {11, 101}} {
		if !slices.Equal(st.Edges[n], want) {
			t.Errorf("#%d is blocked by %v, want %v", n, st.Edges[n], want)
		}
	}
	lastLink := slices.Index(st.Writes, "POST issues/9/dependencies/blocked_by")
	note := slices.Index(st.Writes, "POST issues/8/comments")
	if lastLink < 0 || note < lastLink || st.Writes[len(st.Writes)-1] != "PATCH issues/7" || st.Issue.State != "closed" {
		t.Errorf("writes = %q", st.Writes)
	}
}

// Wrong implementation: adding a note or a closing comment again on a retry.
func TestGroomCommentsArePostedOnce(t *testing.T) {
	f := newGroomFixture(t, 8)
	f.h.results = []string{groomed(t, []groomDraft{draft("One")}, groomNote{Issue: 8, Body: "Differs."})}
	f.mustStep()
	f.edit(func(st *ghState) { st.FailOn, st.Lost = "POST issues/8/comments", true })
	if err := f.step(); err == nil {
		t.Fatal("the note write did not fail")
	}
	f.edit(func(st *ghState) { st.FailOn, st.Lost = "PATCH issues/7", false })
	if err := f.step(); err == nil {
		t.Fatal("the close did not fail")
	}
	f.mustStep()

	closing := f.commentsWith(7, "**Groomed.**")
	if len(f.commentsWith(8, "Differs.")) != 1 || len(closing) != 1 || f.state().Issue.State != "closed" || len(f.created()) != 1 {
		t.Fatalf("writes = %q", f.state().Writes)
	}
	for _, want := range []string{"- #100", "Nothing is built."} {
		if !strings.Contains(closing[0], want) {
			t.Errorf("closing comment lacks %q:\n%s", want, closing[0])
		}
	}
}

// Wrong implementations: an advisory cap, filing a truncated list, or repairing
// without end.
func TestGroomCap(t *testing.T) {
	over := []groomDraft{draft("One"), draft("Two")}
	t.Run("repaired", func(t *testing.T) {
		f := newGroomFixture(t)
		f.s.cfg.Limits.GroomDrafts = 1
		f.h.results = []string{groomed(t, over), groomed(t, over[1:])}
		f.mustStep()
		f.mustStep()
		if len(f.h.specs) != 2 || f.h.specs[1].Resume != "s1" || !strings.Contains(f.h.specs[1].Brief, "the limit is 1") {
			t.Fatalf("runs %+v", f.h.specs)
		}
		if created := f.created(); len(created) != 1 || created[0].Title != "Two" {
			t.Errorf("filed %+v", created)
		}
	})
	t.Run("refused", func(t *testing.T) {
		f := newGroomFixture(t)
		f.s.cfg.Limits.GroomDrafts = 1
		f.h.results = []string{groomed(t, over), groomed(t, over)}
		f.mustStep()
		if len(f.h.specs) != 2 || f.outcomes() != "failed" || len(f.created()) != 0 || f.state().Issue.State != "open" {
			t.Errorf("%d runs, ledger %q, writes %q", len(f.h.specs), f.outcomes(), f.state().Writes)
		}
		if len(f.commentsWith(7, markerPrefix(kindPart))) != 0 {
			t.Error("saved a refused result")
		}
	})
}

// A failed reference read must preserve the last allowed attempt and its usage.
func TestGroomRetriesReferenceValidation(t *testing.T) {
	f := newGroomFixture(t, 8)
	f.s.cfg.Limits.Attempts = 1
	d := draft("One")
	d.BlockedBy = []int{8}
	f.h.results, f.h.inputs = []string{groomed(t, []groomDraft{d})}, []int64{12}
	f.edit(func(st *ghState) { st.FailOn = "GET issues/8" })
	f.mustStep()
	if len(f.created()) != 0 || f.state().Issue.State != "open" {
		t.Fatal("filed before validating the prerequisite")
	}

	f.mustStep()
	f.mustStep()
	l := f.ledger()
	if len(f.h.specs) != 1 || len(l) != 1 || l[0].Outcome != outcomeDrafted || l[0].Cost != 12 ||
		len(l[0].SessionUsage) != 1 || l[0].SessionUsage[0].Input != 12 ||
		f.state().Issue.State != "closed" || !slices.Equal(f.state().Edges[100], []int{8}) {
		t.Fatalf("launches %d, ledger %+v, issue %s, edges %v", len(f.h.specs), l, f.state().Issue.State, f.state().Edges)
	}
}

// A cached session ID does not guarantee a resume, and the fresh repair pays
// for all of its own usage.
func TestGroomRepairsWhenResumeIsUnavailable(t *testing.T) {
	f := newGroomFixture(t)
	f.s.cfg.Limits.GroomDrafts = 1
	f.h.unavailableResume = true
	f.h.results = []string{groomed(t, []groomDraft{draft("One"), draft("Two")}), groomed(t, []groomDraft{draft("Two")})}
	f.h.inputs = []int64{12, 5}
	f.mustStep()
	f.mustStep()

	runs, l := f.h.specs, f.ledger()
	if len(runs) != 3 || runs[1].Resume != "s1" || runs[2].Resume != "" ||
		!strings.Contains(runs[2].Brief, "the limit is 1") || !strings.Contains(runs[2].Brief, "docs/design/x.md") {
		t.Fatalf("launches %+v", runs)
	}
	if len(l) != 1 || l[0].Outcome != outcomeDrafted || l[0].Cost != 17 || f.state().Issue.State != "closed" {
		t.Fatalf("ledger %+v, issue %s", l, f.state().Issue.State)
	}
}

// Wrong implementation: checking only the direct link, which misses a cycle a
// link of the same batch completes. An unrelated cycle must not stop the walk
// or be refused.
func TestGroomRefusesACycle(t *testing.T) {
	f := newGroomFixture(t, 8, 9, 11, 12)
	d := draft("One")
	d.BlockedBy, d.Blocks = []int{11, 8}, []int{9}
	f.h.results = []string{groomed(t, []groomDraft{d})}
	f.mustStep()
	f.edit(func(st *ghState) { st.Edges = map[int][]int{8: {9}, 11: {12}, 12: {11}} })
	f.mustStep()

	st := f.state()
	if !slices.Equal(st.Edges[100], []int{11, 8}) || len(st.Edges[9]) != 0 {
		t.Errorf("edges = %v", st.Edges)
	}
	if st.Issue.State != "open" || !st.Issue.HasLabel(labelActionNeeded) || len(f.statements()) != 1 || !strings.Contains(f.statements()[0], "cycle") {
		t.Errorf("labels %q, statements %q", f.labels(), f.statements())
	}
}

// GitHub can accept the first edge without revealing it to the next walk.
func TestGroomRefusesACycleThroughAnUnseenWrite(t *testing.T) {
	f := newGroomFixture(t, 8)
	d := draft("One")
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	f.h.results = []string{groomed(t, []groomDraft{d})}
	f.mustStep()
	f.edit(func(st *ghState) { st.HideEdges = 100 })
	f.mustStep()

	st := f.state()
	if !slices.Equal(st.Hidden[100], []int{8}) || slices.Contains(st.Writes, "POST issues/8/dependencies/blocked_by") ||
		st.Issue.State != "open" || !st.Issue.HasLabel(labelActionNeeded) {
		t.Fatalf("hidden edges %v, issue %+v, writes %q", st.Hidden, st.Issue, st.Writes)
	}
}

// An open blocker with the same number as a local issue but a different ID
// cannot be assumed to have that local issue's dependencies or no dependencies.
func TestGroomRefusesAnEdgeWithAnUncheckableBlocker(t *testing.T) {
	f := newGroomFixture(t, 8, 9, 10)
	d := draft("One")
	d.BlockedBy = []int{8}
	f.h.results = []string{groomed(t, []groomDraft{d})}
	f.mustStep()
	f.edit(func(st *ghState) {
		st.ForeignBlockers = map[int][]github.Issue{8: {{Number: 9, ID: 98765, State: "open"}}}
	})
	f.mustStep()

	st, statements := f.state(), f.statements()
	if slices.Contains(st.Writes, "POST issues/100/dependencies/blocked_by") || !st.Issue.HasLabel(labelActionNeeded) ||
		len(statements) != 1 || !strings.Contains(statements[0], "#9 (issue ID 98765)") {
		t.Fatalf("writes %q, statements %q", st.Writes, statements)
	}
}

// Part numbering and valid JSON alone cannot prove the accepted batch survived.
func TestGroomRefusesChangedSavedResult(t *testing.T) {
	f := newGroomFixture(t)
	first, second := draft("One"), draft("Two")
	second.After = []int{1}
	f.h.results = []string{groomed(t, []groomDraft{first, second})}
	f.mustStep()
	f.edit(func(st *ghState) { st.FailOn, st.Lost = "POST issues", true })
	if err := f.step(); err == nil {
		t.Fatal("the lost response did not interrupt filing")
	}
	f.edit(func(st *ghState) {
		parts, err := findMarkers[groomPart](st.Comments[7], "me", kindPart)
		if err != nil || len(parts) != 1 {
			t.Fatalf("cannot find the result part: %v", err)
		}
		old, err := encodeMarker(kindPart, parts[0])
		if err != nil {
			t.Fatal(err)
		}
		parts[0].Data = bytes.Replace(parts[0].Data, []byte(`"after":[1]`), []byte(`"after":[9]`), 1)
		changed, err := encodeMarker(kindPart, parts[0])
		if err != nil || changed == old {
			t.Fatalf("could not change the saved dependency: %v", err)
		}
		for i := range st.Comments[7] {
			c := &st.Comments[7][i]
			c.Body = strings.Replace(c.Body, old, changed, 1)
		}
	})
	f.restart()
	f.mustStep()

	st, statements := f.state(), f.statements()
	if len(f.created()) != 1 || len(f.h.specs) != 1 || st.Issue.State != "open" || !st.Issue.HasLabel(labelActionNeeded) ||
		len(statements) != 1 || !strings.Contains(statements[0], "digest") {
		t.Fatalf("writes %q, statements %q, launches %d", st.Writes, statements, len(f.h.specs))
	}
}

// A deleted note target needs a diagnostic instead of an endless retry.
func TestGroomEscalatesWhenANoteTargetDisappears(t *testing.T) {
	f := newGroomFixture(t, 8)
	f.h.results = []string{groomed(t, []groomDraft{draft("One")}, groomNote{Issue: 8, Body: "Differs."})}
	f.mustStep()
	f.edit(func(st *ghState) { st.Others = nil })
	f.mustStep()

	st, statements := f.state(), f.statements()
	if st.Issue.State != "open" || !st.Issue.HasLabel(labelActionNeeded) || len(f.commentsWith(7, "**Groomed.**")) != 0 ||
		len(f.commentsWith(8, "Differs.")) != 0 || len(statements) != 1 || !strings.Contains(statements[0], "issue #8 is unavailable") {
		t.Fatalf("writes %q, statements %q", st.Writes, statements)
	}
}

// A groom source with a retired hold must upgrade it without starting any role,
// even when the old attempt would otherwise be eligible for triage.
func TestGroomUpgradesARetiredHold(t *testing.T) {
	f := newGroomFixture(t)
	f.s.cfg.Limits.Triages = 2
	f.edit(func(st *ghState) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: labelStuck}) })
	f.record(issue70()...)
	f.mustStep()
	st := f.state()
	if len(f.h.specs) != 0 || st.Issue.State != "open" || st.Issue.HasLabel(labelStuck) ||
		!st.Issue.HasLabel(labelActionNeeded) || len(f.statements()) != 1 {
		t.Fatalf("launches %d, labels %q, statements %q", len(f.h.specs), f.labels(), f.statements())
	}
}

// Only a regular file committed at the requested path can be groomed.
func TestGroomRefusesDesignsOutsideTheTree(t *testing.T) {
	for name, file := range map[string]string{
		"symlinked parent":   "docs/design/escape/host.md",
		"overlong component": "docs/design/" + strings.Repeat("x", 300) + ".md",
	} {
		t.Run(name, func(t *testing.T) {
			f := newGroomFixture(t)
			host := t.TempDir()
			if err := os.WriteFile(filepath.Join(host, "host.md"), []byte("# Host"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(host, filepath.Join(f.repo.origin, "docs/design/escape")); err != nil {
				t.Fatal(err)
			}
			f.repo.commit("main", nil, "add design symlink")
			f.edit(func(st *ghState) { st.Issue.Body = "**Design:** " + file })
			f.mustStep()

			if len(f.h.specs) != 0 || !f.state().Issue.HasLabel(labelActionNeeded) || len(f.statements()) != 1 {
				t.Fatalf("launches %d, labels %q, statements %q", len(f.h.specs), f.labels(), f.statements())
			}
		})
	}
}

// Wrong implementation: taking the first of several designs, or a path outside
// docs/design/.
func TestDesignRef(t *testing.T) {
	for body, want := range map[string]string{
		"**Design:** docs/design/a.md":                   "docs/design/a.md",
		"**Design:** `docs/design/a.md#plan`":            "docs/design/a.md",
		"x\n\n**Design:** [a](docs/design/a.md#plan).\n": "docs/design/a.md",
		"no line": "",
		"**Design:** `docs/design/a.md`, `docs/design/b.md`":         "",
		"**Design:** docs/design/a.md\n**Design:** docs/design/b.md": "",
		"**Design:** docs/design/../../a.md":                         "",
		"**Design:** README.md":                                      "",
		"**Design:** https://example.test/docs/design/a.md":          "",
	} {
		file, _, err := designRef(body)
		if file != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", body, file, err)
		}
	}
}
