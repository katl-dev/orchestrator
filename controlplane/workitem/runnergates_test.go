package workitem

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/target"
)

const runnerGateTarget = `
[commands]
check = ["test"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[gates.vm]
command = ["vm"]
timeout = "1h"
`

const (
	runnerGatePaths      = runnerGateTarget + "paths = [\"boot/**\"]\n"
	runnerGateWithSecond = runnerGatePaths + "\n[gates.zz]\ncommand = [\"other\"]\ntimeout = \"1h\"\n"
	thirdGateHead        = "5555555555555555555555555555555555555555"
	runnerGateBase       = "6666666666666666666666666666666666666666"
)

type apiGateCheck struct {
	ID         int
	App        struct{ ID int }
	Head       string `json:"head_sha"`
	Key        string `json:"external_id"`
	Name       string
	Status     string
	Conclusion string
	Output     struct{ Title, Summary string }
}

type runnerGateAPI struct {
	*gateAPI
	trees                      map[string]string
	treeReads, checkReads      []string
	treeFailure, createFailure int
	loseCreate, hideChecks     bool
	checks                     []apiGateCheck
	creates, updates           int
}

func (g *runnerGateAPI) serve(w http.ResponseWriter, r *http.Request) bool {
	const treesPath = "/repos/o/r/git/trees/"
	const checksPath = "/repos/o/r/check-runs"
	const commitPath = "/repos/o/r/commits/"
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, treesPath):
		head := strings.TrimPrefix(r.URL.Path, treesPath)
		g.treeReads = append(g.treeReads, head)
		if r.URL.Query().Get("recursive") != "1" {
			g.t.Errorf("tree read was not recursive: %s", r.URL)
		}
		if g.treeFailure != 0 {
			w.WriteHeader(g.treeFailure)
		} else if tree, ok := g.trees[head]; ok {
			_, _ = fmt.Fprint(w, tree)
		} else {
			g.t.Errorf("unexpected tree read for %s", head)
			http.NotFound(w, r)
		}
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/compare/"+initialGateHead+"..."+thirdGateHead:
		// Merge-base compare after the rebase misses a change between the trees.
		g.reply(w, map[string]any{"files": []map[string]string{{"filename": "README.md"}}})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/compare/"+runnerGateBase+"..."+initialGateHead:
		g.compared = append(g.compared, runnerGateBase+"..."+initialGateHead)
		g.reply(w, map[string]any{"files": []map[string]string{{"filename": "boot/kernel"}}})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, commitPath):
		head := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, commitPath), "/check-runs")
		g.checkReads = append(g.checkReads, head)
		checks := []apiGateCheck{}
		for _, check := range g.checks {
			if !g.hideChecks && check.Head == head && check.Name == r.URL.Query().Get("check_name") {
				checks = append(checks, check)
			}
		}
		g.reply(w, map[string]any{"check_runs": checks})
	case r.Method == http.MethodPost && r.URL.Path == checksPath:
		g.creates++
		var check apiGateCheck
		if err := json.NewDecoder(r.Body).Decode(&check); err != nil {
			g.t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			break
		}
		if g.createFailure != 0 && !g.loseCreate {
			w.WriteHeader(g.createFailure)
			break
		}
		check.ID, check.App.ID = len(g.checks)+1, 42
		g.checks = append(g.checks, check)
		if g.createFailure != 0 {
			w.WriteHeader(g.createFailure)
			break
		}
		g.reply(w, map[string]int{"id": check.ID})
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, checksPath+"/"):
		g.updates++
		id, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, checksPath+"/"))
		if err != nil || id < 1 || id > len(g.checks) {
			g.t.Errorf("bad check update path %s", r.URL.Path)
			http.NotFound(w, r)
			break
		}
		if err := json.NewDecoder(r.Body).Decode(&g.checks[id-1]); err != nil {
			g.t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
		}
	default:
		return false
	}
	return true
}

type runnerGateFixture struct {
	gateFixture
	remote   *runnerGateAPI
	pacing   *budget.Budget
	now      time.Time
	material fakeMaterial
}

func setupRunnerGate(t *testing.T, cfg string, environments ...string) *runnerGateFixture {
	t.Helper()
	heads := []string{initialGateHead, firstGateHead, thirdGateHead}
	base := &gateAPI{base: "release/1", baseOID: runnerGateBase, state: "OPEN", diffs: make(map[string][]string)}
	api := &runnerGateAPI{gateAPI: base, trees: make(map[string]string)}
	base.extra = api.serve
	for _, head := range heads {
		base.diffs[head] = []string{"boot/kernel"}
		api.trees[head] = `{"tree":[{"path":"boot/kernel","type":"blob","mode":"100644","sha":"kernel-1"}]}`
	}
	f := &runnerGateFixture{gateFixture: newGateFixture(t, base), remote: api, now: time.Now(), material: true}
	pacing, err := budget.New(f.store, fixtureAgents(false), nil, budget.Config{Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.pacing = pacing
	f.configure(cfg)
	ctx := t.Context()
	if _, err := f.store.Write(ctx, f.key, controlplane.Change{
		Phase: "admitted",
		Data:  json.RawMessage(`{"issue":7}`),
		Cause: "admitted",
	}); err != nil {
		t.Fatal(err)
	}
	for i, env := range environments {
		if env == "" {
			continue
		}
		push := controlplane.Push{
			AttemptID:   f.attempt,
			Number:      int64(i + 1),
			Commit:      heads[i],
			Kind:        controlplane.PushPassing,
			Environment: env,
		}
		if _, move, err := f.store.RecordPush(ctx, push); err != nil || !move {
			t.Fatalf("record passing push: (%t, %v)", move, err)
		}
		if err := f.store.RecordPushOutcome(ctx, f.attempt, push.Number, controlplane.PushMoved); err != nil {
			t.Fatal(err)
		}
	}
	if _, apply, err := f.store.EndAttempt(ctx, f.attempt, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Session: "holder-session"}); err != nil || !apply {
		t.Fatalf("end author attempt = (%t, %v)", apply, err)
	}
	if _, err := f.store.SettleApplied(ctx, f.attempt); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *runnerGateFixture) changeAPI(edit func(*runnerGateAPI)) {
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	edit(f.remote)
}

func (f *runnerGateFixture) reconcile() (time.Duration, error) {
	// Only the store survives controller replacement.
	issues := &fakeRepository{state: "OPEN"}
	r := newReconciler(f.store, f.leases, f.pacing, f.client, issues, f.material, nil)
	r.now = func() time.Time { return f.now }
	return r.reconcile(f.t.Context(), f.key)
}

func (f *runnerGateFixture) pass() time.Duration {
	f.t.Helper()
	after, err := f.reconcile()
	if err != nil {
		f.t.Fatal(err)
	}
	return after
}

func (f *runnerGateFixture) sync(reports ...controlplane.AttemptReport) []controlplane.LeaseGrant {
	f.t.Helper()
	reply, err := f.leases.Sync(f.t.Context(), "worker", controlplane.SyncReport{
		FreeSlots:        map[string]int{"build": 1},
		Attempts:         reports,
		SupportsGateBase: true,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return reply.Granted
}

func (f *runnerGateFixture) grant(head, name string) controlplane.LeaseGrant {
	f.t.Helper()
	leases := f.sync()
	if name == "" && len(leases) == 0 {
		return controlplane.LeaseGrant{}
	}
	if len(leases) != 1 {
		f.t.Fatalf("leases = %+v, want gate %q on %q", leases, name, head)
	}
	gate, ok := leases[0].Inputs.(controlplane.GateLease)
	if !ok || gate.Gate.Name != name ||
		leases[0].StartHead != head || gate.Base != runnerGateBase || leases[0].Role != "" {
		f.t.Fatalf("leases = %+v, want gate %q on %q", leases, name, head)
	}
	return leases[0]
}

func (f *runnerGateFixture) finish(lease controlplane.LeaseGrant, status string) {
	f.t.Helper()
	result := &controlplane.AttemptResult{Outcome: measures.OutcomeDone}
	switch status {
	case "":
		result.Outcome = measures.OutcomeFailed
	case "error":
		result.Gate = &controlplane.GateResult{Status: status, Error: "environment unavailable"}
	default:
		result.Gate = &controlplane.GateResult{
			Status:      status,
			Environment: "gate-shell-on-a-different-system",
			Report:      fmt.Appendf(nil, `{"status":%q,"summary":"gate report","failures":[]}`, status),
		}
	}
	if leases := f.sync(controlplane.AttemptReport{ID: lease.ID, Generation: lease.Generation, Result: result}); len(leases) != 0 {
		f.t.Fatalf("leased a second run before settlement: %+v", leases)
	}
	f.state(lease, measures.StateEnded)
}

func (f *runnerGateFixture) state(lease controlplane.LeaseGrant, want measures.State) controlplane.AttemptRecord {
	f.t.Helper()
	record, err := f.store.Attempt(f.t.Context(), lease.ID)
	if err != nil || record.State != want {
		f.t.Fatalf("attempt state = %s (%v), want %s", record.State, err, want)
	}
	return record
}

func (f *runnerGateFixture) run(head, name, status string) {
	f.t.Helper()
	f.pass()
	lease := f.grant(head, name)
	f.finish(lease, status)
	f.pass()
	f.state(lease, measures.StateSettled)
}

func (f *runnerGateFixture) check(head, name, conclusion, summary, carry string) {
	f.t.Helper()
	f.changeAPI(func(api *runnerGateAPI) {
		var found []apiGateCheck
		for _, check := range api.checks {
			if check.Head == head && check.Name == name {
				found = append(found, check)
			}
		}
		if conclusion == "" && len(found) == 0 {
			return
		}
		if len(found) != 1 || found[0].Status != "completed" || found[0].Conclusion != conclusion ||
			found[0].Key != head+"/"+name || !strings.Contains(found[0].Output.Summary, summary) {
			f.t.Fatalf("checks on %s for %s = %+v, want %q with summary %q", head, name, found, conclusion, summary)
		}
		if carry != "" && (!strings.Contains(found[0].Output.Title, carry[:7]) || !strings.Contains(found[0].Output.Summary, carry)) {
			f.t.Fatalf("carried check does not name the run head %s: %+v", carry, found[0])
		}
	})
}

// A runner pass satisfies the gate alongside CI. A failed check or a command
// error starts one fix with the holder's session and the runner's report.
func TestRunnerGateContributesToPhase(t *testing.T) {
	for _, status := range []string{"pass", "fail", "error"} {
		t.Run(status, func(t *testing.T) {
			f := setupRunnerGate(t, runnerGatePaths+ciConfig, "shell", "shell")
			approve := func(generation int64, head string) {
				t.Helper()
				if err := RecordReview(t.Context(), f.store, issueNumber, Review{Generation: generation, Head: head, Verdict: review.Approve}); err != nil {
					t.Fatal(err)
				}
			}
			phase := func(want Phase) {
				t.Helper()
				row, err := f.store.Get(t.Context(), f.key)
				if err != nil || row.Phase != string(want) {
					t.Fatalf("phase = %q (%v), want %q", row.Phase, err, want)
				}
			}
			f.changeAPI(func(api *runnerGateAPI) {
				api.checkRuns = []map[string]any{{"id": 99, "name": "CI", "app": map[string]string{"slug": "github-actions"}, "conclusion": "success"}}
			})
			approve(1, initialGateHead)
			f.pass()
			phase(WaitChecks)
			lease := f.grant(initialGateHead, "vm")
			f.finish(lease, status)
			f.pass()
			f.pass()
			f.grant("", "")
			if status != "pass" {
				phase(ToFix)
				answer, err := f.leases.Sync(t.Context(), "worker", controlplane.SyncReport{
					Labels:    []string{"fixture"},
					FreeSlots: map[string]int{"agent": 1},
				})
				if err != nil || len(answer.Granted) != 1 {
					t.Fatalf("fix grants = %+v, error %v", answer.Granted, err)
				}
				fix := answer.Granted[0]
				want := "gate report"
				if status == "error" {
					want = "environment unavailable"
				}
				if fix.Role != implementer || fix.Resume != "holder-session" || fix.StartHead != initialGateHead {
					t.Fatalf("fix grant = %+v", fix)
				}
				for _, brief := range []string{fix.Brief, fix.ResumeBrief} {
					if !strings.Contains(brief, want) || strings.Contains(brief, "CI gate") {
						t.Fatalf("fix brief = %q, want runner report %q", brief, want)
					}
				}
				f.pass()
				f.pass()
				answer, err = f.leases.Sync(t.Context(), "worker", controlplane.SyncReport{
					Labels:    []string{"fixture"},
					FreeSlots: map[string]int{"agent": 1},
				})
				if err != nil || len(answer.Granted) != 0 {
					t.Fatalf("duplicate fix = %+v, error %v", answer.Granted, err)
				}
				return
			}
			phase(ReadyToMerge)
			f.changeAPI(func(api *runnerGateAPI) { api.head = firstGateHead })
			approve(2, firstGateHead)
			f.pass()
			f.check(firstGateHead, "vm", "success", "gate report", initialGateHead)
			f.pass()
			phase(ReadyToMerge)
			f.grant("", "")
		})
	}
}

// A delivery that publishes a new head with the same gate error must go to
// the debugger instead of starting another implementer fix or rerunning a gate.
func TestRunnerGateRepeatedErrorRoutesToDebugger(t *testing.T) {
	f := setupRunnerGate(t, runnerGateWithSecond, "shell")
	ctx := t.Context()
	grantAuthor := func(role, head string) controlplane.LeaseGrant {
		t.Helper()
		answer, err := f.leases.Sync(ctx, "worker", controlplane.SyncReport{
			Labels:    []string{"fixture"},
			FreeSlots: map[string]int{"agent": 1},
		})
		if err != nil || len(answer.Granted) != 1 || answer.Granted[0].Role != role || answer.Granted[0].StartHead != head {
			t.Fatalf("grants = %+v, error %v, want %s on %s", answer.Granted, err, role, head)
		}
		return answer.Granted[0]
	}
	f.run(initialGateHead, "vm", "error")
	f.pass()
	fix := grantAuthor(implementer, initialGateHead)
	push := controlplane.Push{
		AttemptID:   fix.ID,
		Number:      1,
		Commit:      firstGateHead,
		Replaces:    initialGateHead,
		Kind:        controlplane.PushPassing,
		Environment: "shell",
	}
	if _, move, err := f.store.RecordPush(ctx, push); err != nil || !move {
		t.Fatalf("record passing push: (%t, %v)", move, err)
	}
	if err := f.store.RecordPushOutcome(ctx, fix.ID, push.Number, controlplane.PushMoved); err != nil {
		t.Fatal(err)
	}
	if _, apply, err := f.store.EndAttempt(ctx, fix.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
		t.Fatalf("end author attempt = (%t, %v)", apply, err)
	}
	if _, err := f.store.SettleApplied(ctx, fix.ID); err != nil {
		t.Fatal(err)
	}
	f.changeAPI(func(api *runnerGateAPI) { api.head = firstGateHead })
	f.run(firstGateHead, "vm", "error")
	f.check(firstGateHead, "vm", "failure", "environment unavailable", "")
	f.pass()
	f.grant("", "")
	debug := grantAuthor(debugger, firstGateHead)
	for _, want := range []string{"## Failed checks", "The same runner gate error remained after an earlier delivery.", "environment unavailable"} {
		if !strings.Contains(debug.Brief, want) {
			t.Fatalf("debugger brief = %q, missing %q", debug.Brief, want)
		}
	}
}

// Reject comparing status alone, looking past an intervening result, or
// treating work that did not deliver a fix as an answer to the gate error.
func TestRunnerGateErrorRepeatRule(t *testing.T) {
	definition := target.Gate{Command: []string{"vm"}}
	first := controlplane.RecordedGateResult{
		Generation: 2,
		GateRun:    controlplane.GateRun{Name: "vm", Definition: definition},
		GateResult: controlplane.GateResult{Status: "error", Error: "environment unavailable"},
	}
	current := first
	current.Generation = 5
	done := controlplane.AttemptRecord{
		Grant:      controlplane.Grant{Role: implementer},
		Generation: 3,
		State:      measures.StateSettled,
		Settlement: measures.SettlementApplied,
		Outcome:    measures.OutcomeDone,
	}
	rebase, failed, discovery, debug := done, done, done, done
	rebase.Role = controlplane.RebaseRole
	failed.Outcome = measures.OutcomeFailed
	discovery.Result = json.RawMessage(`{"status":"workflow"}`)
	debug.Role = debugger
	intervening := func(status, diagnostic string, gate target.Gate) []controlplane.RecordedGateResult {
		middle := first
		middle.Generation, middle.Status, middle.Error, middle.Definition = 4, status, diagnostic, gate
		return []controlplane.RecordedGateResult{first, middle, current}
	}
	consecutive := []controlplane.RecordedGateResult{first, current}
	for _, tc := range []struct {
		name    string
		current controlplane.RecordedGateResult
		results []controlplane.RecordedGateResult
		author  controlplane.AttemptRecord
		want    bool
	}{
		{"done delivery", current, consecutive, done, true},
		{"done debugger delivery", current, consecutive, debug, true},
		{"unchanged head", first, []controlplane.RecordedGateResult{first}, done, true},
		{"earlier delivery in the same run of errors", current, intervening("error", first.Error, definition), done, true},
		{"different diagnostic", current, intervening("error", "tool unavailable", definition), done, false},
		{"different definition", current, intervening("error", first.Error, target.Gate{Command: []string{"other"}}), done, false},
		{"intervening pass", current, intervening("pass", "", definition), done, false},
		{"intervening fail", current, intervening("fail", "", definition), done, false},
		{"only rebase", current, consecutive, rebase, false},
		{"only failed author", current, consecutive, failed, false},
		{"only workflow discovery", current, consecutive, discovery, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := gateErrorRepeated(tc.current, tc.results, []controlplane.AttemptRecord{tc.author}); got != tc.want {
				t.Fatalf("repeated = %t, want %t", got, tc.want)
			}
		})
	}
}

// Reject validating a direct result or a stored carry against the current base.
func TestRunnerGateResultSurvivesBaseMove(t *testing.T) {
	for _, test := range []struct {
		name, status, conclusion string
		carry, retarget          bool
		phase                    Phase
	}{
		{name: "direct pass", status: "pass", conclusion: "success", phase: ReadyToMerge},
		{name: "direct failure", status: "fail", conclusion: "failure", phase: ToFix},
		{name: "carried pass with retarget", status: "pass", conclusion: "success", carry: true, retarget: true, phase: ReadyToMerge},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setupRunnerGate(t, runnerGatePaths+ciConfig, "shell", "shell")
			f.changeAPI(func(api *runnerGateAPI) {
				api.checkRuns = []map[string]any{{"id": 99, "name": "CI", "app": map[string]string{"slug": "github-actions"}, "conclusion": "success"}}
			})
			approve := func(generation int64, head string) {
				t.Helper()
				if err := RecordReview(t.Context(), f.store, issueNumber, Review{Generation: generation, Head: head, Verdict: review.Approve}); err != nil {
					t.Fatal(err)
				}
			}
			approve(1, initialGateHead)
			f.run(initialGateHead, "vm", test.status)
			head, carry := initialGateHead, ""
			if test.carry {
				head, carry = firstGateHead, initialGateHead
				f.changeAPI(func(api *runnerGateAPI) { api.head = head })
				approve(2, head)
				f.pass()
			}
			assertPhase := func() {
				t.Helper()
				row, err := f.store.Get(t.Context(), f.key)
				if err != nil || row.Phase != string(test.phase) {
					t.Fatalf("phase = %q (%v), want %q", row.Phase, err, test.phase)
				}
			}
			f.pass()
			assertPhase()
			f.check(head, "vm", test.conclusion, "gate report", carry)
			var creates, treeReads int
			f.changeAPI(func(api *runnerGateAPI) {
				creates, treeReads = api.creates, len(api.treeReads)
				api.baseOID = "7777777777777777777777777777777777777777"
				if test.retarget {
					api.base = "release/2"
				}
			})
			f.pass()
			f.pass()
			f.grant("", "")
			f.check(head, "vm", test.conclusion, "gate report", carry)
			assertPhase()
			f.changeAPI(func(api *runnerGateAPI) {
				if api.creates != creates || len(api.treeReads) != treeReads {
					t.Fatalf("base move made %d new check creates and %d new tree reads", api.creates-creates, len(api.treeReads)-treeReads)
				}
			})
		})
	}
}

// Reject comparing the original run head against its base as a condition of carry.
func TestRunnerGateCarriesAcrossBaseChange(t *testing.T) {
	f := setupRunnerGate(t, runnerGatePaths, "shell", "shell")
	f.run(initialGateHead, "vm", "pass")
	f.changeAPI(func(api *runnerGateAPI) {
		api.head, api.baseOID = firstGateHead, "7777777777777777777777777777777777777777"
		api.diffs[firstGateHead] = append(api.diffs[firstGateHead], "docs/guide")
		api.trees[firstGateHead] = strings.Replace(api.trees[firstGateHead], `{"tree":[`,
			`{"tree":[{"path":"docs/guide","type":"blob","mode":"100644","sha":"guide"},`, 1)
	})
	f.pass()
	f.grant("", "")
	f.check(firstGateHead, "vm", "success", "gate report", initialGateHead)
	f.changeAPI(func(api *runnerGateAPI) {
		if slices.Contains(api.compared, runnerGateBase+"..."+initialGateHead) {
			t.Fatalf("carry compared the run head against its base: %v", api.compared)
		}
	})
}

// Reject deducing reuse from merge-base compare, or using the last carrying
// head as the source of the next comparison.
func TestRunnerGateCarriesFromRunHead(t *testing.T) {
	f := setupRunnerGate(t, runnerGatePaths, "shell", "shell", "shell")
	f.run(initialGateHead, "vm", "pass")
	f.check(initialGateHead, "vm", "success", "gate report", "")
	f.changeAPI(func(api *runnerGateAPI) { api.head = firstGateHead })
	f.pass()
	f.grant("", "")
	f.check(firstGateHead, "vm", "success", "gate report", initialGateHead)

	// The persisted carry should recover and keep its check without a new tree read.
	f.changeAPI(func(api *runnerGateAPI) { api.treeFailure = http.StatusServiceUnavailable })
	f.pass()
	f.grant("", "")
	f.changeAPI(func(api *runnerGateAPI) {
		if api.creates != 2 || !slices.Equal(api.treeReads, []string{initialGateHead, firstGateHead}) {
			t.Fatalf("repeat made another create or tree read: %d creates, %v tree reads", api.creates, api.treeReads)
		}
		api.head, api.treeFailure = thirdGateHead, 0
		api.treeReads = nil
		api.trees[thirdGateHead] = strings.ReplaceAll(api.trees[initialGateHead], "kernel-1", "kernel-rebased")
	})
	f.pass()
	f.pass()
	f.grant(thirdGateHead, "vm")
	f.pass()
	f.grant("", "")
	f.changeAPI(func(api *runnerGateAPI) {
		for _, read := range api.treeReads {
			if read == firstGateHead {
				t.Fatalf("used the carrying head as a tree diff source: %v", api.treeReads)
			}
		}
		if !slices.Contains(api.treeReads, initialGateHead) || !slices.Contains(api.treeReads, thirdGateHead) {
			t.Fatalf("did not compare the run head and the new head: %v", api.treeReads)
		}
	})
}

// Reject re-deciding a saved carry when the head also has a run under an
// obsolete definition.
func TestRunnerGateKeepsCarryOverObsoleteRun(t *testing.T) {
	f := setupRunnerGate(t, runnerGatePaths, "shell", "shell")
	f.run(initialGateHead, "vm", "pass")
	cfg := strings.ReplaceAll(runnerGatePaths, `["vm"]`, `["changed"]`)
	if err := f.store.RecordTarget([]byte(cfg), "new-definition"); err != nil {
		t.Fatal(err)
	}
	f.changeAPI(func(api *runnerGateAPI) { api.head = firstGateHead })
	f.run(firstGateHead, "vm", "pass")
	f.changeAPI(func(api *runnerGateAPI) { api.head = initialGateHead })
	f.pass()
	f.check(initialGateHead, "vm", "success", "gate report", firstGateHead)
	f.changeAPI(func(api *runnerGateAPI) {
		api.treeReads = nil
		api.treeFailure = http.StatusNotFound
	})
	f.pass()
	f.grant("", "")
	f.check(initialGateHead, "vm", "success", "gate report", firstGateHead)
	f.changeAPI(func(api *runnerGateAPI) {
		if len(api.treeReads) != 0 {
			t.Fatalf("rechecked the trees for a stored carry: %v", api.treeReads)
		}
	})
}

// Reject leasing to a runner that would ignore the PR base, or granting
// previously selected demand after a new path filter excludes the head.
func TestRunnerGateDropsDemandFromOldConfig(t *testing.T) {
	f := setupRunnerGate(t, runnerGatePaths)
	f.pass()
	reply, err := f.leases.Sync(t.Context(), "old-worker", controlplane.SyncReport{FreeSlots: map[string]int{"build": 1}})
	if err != nil || len(reply.Granted) != 0 {
		t.Fatalf("sync from a runner without PR base support = (%+v, %v)", reply.Granted, err)
	}
	cfg := strings.ReplaceAll(runnerGatePaths, "boot/**", "docs/**")
	if err := f.store.RecordTarget([]byte(cfg), "new-paths"); err != nil {
		t.Fatal(err)
	}
	f.grant("", "")
	f.pass()
	f.grant("", "")
	f.check(initialGateHead, "vm", "", "", "")
}

// Reject carrying without every prerequisite, and scheduling a gate whose
// paths miss the head's diff against its merge base.
func TestRunnerGateRequirements(t *testing.T) {
	for _, tc := range []struct {
		name, config, oldEnv, newEnv string
		edit                         func(*runnerGateAPI)
		reconfigure                  bool
		wantRun                      bool
	}{
		{
			name:   "unrelated head",
			oldEnv: "shell",
			newEnv: "shell",
			edit: func(api *runnerGateAPI) {
				api.diffs[firstGateHead] = []string{"README.md"}
			},
		},
		{name: "changed definition", oldEnv: "shell", newEnv: "shell", reconfigure: true, wantRun: true},
		{name: "changed environment", oldEnv: "shell", newEnv: "changed", wantRun: true},
		{name: "unknown current environment", oldEnv: "shell", wantRun: true},
		{name: "unknown earlier environment", newEnv: "shell", wantRun: true},
		{name: "both environments unknown", wantRun: true},
		{name: "unconditional", config: runnerGateTarget, oldEnv: "shell", newEnv: "shell", wantRun: true},
		{
			name:    "truncated merge-base diff",
			oldEnv:  "shell",
			newEnv:  "shell",
			wantRun: true,
			edit: func(api *runnerGateAPI) {
				api.diffs[firstGateHead] = slices.Repeat([]string{"README.md"}, 300)
			},
		},
		{
			name:    "truncated tree",
			oldEnv:  "shell",
			newEnv:  "shell",
			wantRun: true,
			edit: func(api *runnerGateAPI) {
				api.trees[firstGateHead] = `{"tree":[],"truncated":true}`
			},
		},
		{
			name:    "unavailable tree",
			oldEnv:  "shell",
			newEnv:  "shell",
			wantRun: true,
			edit: func(api *runnerGateAPI) {
				api.treeFailure = http.StatusNotFound
			},
		},
		{
			name:    "replacement PR",
			oldEnv:  "shell",
			newEnv:  "shell",
			wantRun: true,
			edit: func(api *runnerGateAPI) {
				api.pr++
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.config
			if cfg == "" {
				cfg = runnerGatePaths
			}
			f := setupRunnerGate(t, cfg, tc.oldEnv, tc.newEnv)
			f.run(initialGateHead, "vm", "pass")
			if tc.reconfigure {
				if err := f.store.RecordTarget([]byte(strings.ReplaceAll(cfg, `["vm"]`, `["changed"]`)), "new-config"); err != nil {
					t.Fatal(err)
				}
			}
			f.changeAPI(func(api *runnerGateAPI) {
				api.head = firstGateHead
				if tc.edit != nil {
					tc.edit(api)
				}
			})
			f.pass()
			if tc.wantRun {
				f.grant(firstGateHead, "vm")
			} else {
				f.grant("", "")
			}
			f.check(firstGateHead, "vm", "", "", "")
		})
	}
}

// Reject finding an older pass once a later run failed, and counting either
// failure toward a role's debugger threshold.
func TestRunnerGateLatestFailureRequiresRun(t *testing.T) {
	f := setupRunnerGate(t, runnerGatePaths, "shell", "shell", "shell")
	f.run(initialGateHead, "vm", "pass")
	f.changeAPI(func(api *runnerGateAPI) {
		api.head = firstGateHead
		api.trees[firstGateHead] = strings.ReplaceAll(api.trees[initialGateHead], "kernel-1", "kernel-2")
	})
	f.run(firstGateHead, "vm", "fail")
	f.check(firstGateHead, "vm", "failure", "gate report", "")
	f.changeAPI(func(api *runnerGateAPI) { api.head = thirdGateHead })
	f.run(thirdGateHead, "vm", "fail")
	f.pass()
	f.grant("", "")
	attempts, err := f.store.WorkItemAttempts(t.Context(), f.key.ID)
	if err != nil {
		t.Fatal(err)
	}
	if role := nextRole(ToFix, Facts{Attempts: attempts}); role != implementer {
		t.Fatalf("two failed gates changed the wanted role to %q", role)
	}
	roleFail := controlplane.AttemptRecord{
		Grant:      controlplane.Grant{Role: implementer},
		State:      measures.StateSettled,
		Settlement: measures.SettlementApplied,
		Outcome:    measures.OutcomeFailed,
	}
	if role := nextRole(ToFix, Facts{Attempts: []controlplane.AttemptRecord{roleFail, attempts[1], roleFail}}); role != debugger {
		t.Fatalf("a passing gate reset role failures, wanted %q", role)
	}
}

// Reject treating a temporary read error as either an empty diff or a reason
// to immediately spend a runner slot.
func TestRunnerGateRetriesPathReads(t *testing.T) {
	for _, read := range []string{"compare", "tree"} {
		t.Run(read, func(t *testing.T) {
			f := setupRunnerGate(t, runnerGatePaths, "shell", "shell")
			f.run(initialGateHead, "vm", "pass")
			f.changeAPI(func(api *runnerGateAPI) {
				api.head = firstGateHead
				if read == "compare" {
					api.fail = "compare"
				} else {
					api.treeFailure = http.StatusServiceUnavailable
				}
			})
			if _, err := f.reconcile(); err == nil {
				t.Fatalf("%s outage did not request a retry", read)
			}
			f.grant("", "")
			f.check(firstGateHead, "vm", "", "", "")
			f.changeAPI(func(api *runnerGateAPI) { api.fail, api.treeFailure = "", 0 })
			f.pass()
			f.grant("", "")
			f.check(firstGateHead, "vm", "success", "gate report", initialGateHead)
		})
	}
}

// Reject settling before a check exists, writing on the current PR head,
// or creating a second run after losing GitHub's answer to a create.
func TestRunnerGateSettlesAfterCheck(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		lost, moves bool
	}{
		{name: "refused create", status: http.StatusForbidden},
		{name: "lost create", status: http.StatusServiceUnavailable, lost: true, moves: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupRunnerGate(t, runnerGatePaths, "shell", "shell")
			f.pass()
			lease := f.grant(initialGateHead, "vm")
			f.changeAPI(func(api *runnerGateAPI) {
				api.createFailure, api.loseCreate = tc.status, tc.lost
				if tc.moves {
					api.head = firstGateHead
				}
			})
			f.finish(lease, "pass")
			after, err := f.reconcile()
			if tc.lost && (err != nil || after <= 0 || after >= interval) || !tc.lost && err == nil {
				t.Fatalf("create failure returned (%v, %v)", after, err)
			}
			f.state(lease, measures.StateEnded)
			f.changeAPI(func(api *runnerGateAPI) { api.createFailure = 0 })
			f.now = f.now.Add(after + time.Second)
			f.pass()
			f.state(lease, measures.StateSettled)
			f.check(initialGateHead, "vm", "success", "gate report", "")
			f.check(firstGateHead, "vm", "", "", "")
			f.changeAPI(func(api *runnerGateAPI) {
				want := 2
				if tc.lost {
					want = 1
				}
				if api.creates != want {
					t.Fatalf("posted %d times, want %d posts", api.creates, want)
				}
			})
			f.pass()
			f.grant("", "")
		})
	}
}

// Reject dropping the keeper's next observation once a retried create settles,
// or continuing to observe its strays after the PR moves to another head.
func TestRunnerGateWatchesLateCheck(t *testing.T) {
	f := setupRunnerGate(t, runnerGateWithSecond, "shell", "shell")
	f.pass()
	lease := f.grant(initialGateHead, "vm")
	f.finish(lease, "pass")
	f.changeAPI(func(api *runnerGateAPI) {
		api.createFailure, api.loseCreate, api.hideChecks = http.StatusServiceUnavailable, true, true
	})
	f.pass()
	f.changeAPI(func(api *runnerGateAPI) { api.createFailure = 0 })
	for range 5 {
		// GitHub has accepted the first run but the list has not shown it.
		f.now = f.now.Add(6 * time.Minute)
		f.pass()
	}
	f.state(lease, measures.StateSettled)
	f.pass()
	f.grant(initialGateHead, "zz")
	f.changeAPI(func(api *runnerGateAPI) {
		if api.creates != 2 || len(api.checks) != 2 {
			t.Fatalf("expected a repeat after empty observations, got %d creates and %d checks", api.creates, len(api.checks))
		}
		api.checks[0].Output.Summary = "stale"
		api.hideChecks = false
	})
	r := reconciler{store: f.store}
	check, err := r.loadGatePublication(t.Context(), initialGateHead, "vm")
	if err != nil || !check.Intent.Watching(f.now) {
		t.Fatalf("expected an active stray watch after the repeat: %+v (%v)", check.Intent, err)
	}
	f.now = check.Intent.NextAt.Add(-time.Second)
	if wait := f.pass(); wait != time.Second {
		t.Fatalf("reconcile waits %v for the stray watch", wait)
	}
	f.now = f.now.Add(time.Second)
	f.pass()
	f.changeAPI(func(api *runnerGateAPI) {
		if summary := api.checks[0].Output.Summary; !strings.Contains(summary, "gate report") {
			t.Fatalf("stray did not receive the gate report: %q", summary)
		}
		api.head = firstGateHead
		api.checkReads = nil
	})
	f.now = f.now.Add(5 * time.Minute)
	f.pass()
	f.changeAPI(func(api *runnerGateAPI) {
		if slices.Contains(api.checkReads, initialGateHead) {
			t.Fatalf("reconcile listed checks for a departed head: %v", api.checkReads)
		}
	})
}

// Reject losing an unfinished carry when the PR moves and the new head has a
// gate in flight. A second gate on the carrying head waits for publication.
func TestRunnerGateFinishesDepartedCarry(t *testing.T) {
	cfg := runnerGateWithSecond + "paths = [\"docs/**\"]\n"
	f := setupRunnerGate(t, cfg, "shell", "shell")
	f.run(initialGateHead, "vm", "pass")
	f.changeAPI(func(api *runnerGateAPI) {
		api.head = firstGateHead
		api.diffs[firstGateHead] = append(api.diffs[firstGateHead], "docs/page")
		api.createFailure = http.StatusServiceUnavailable
	})
	if wait := f.pass(); wait <= 0 || wait >= interval {
		t.Fatalf("pending carry returned wait %v", wait)
	}
	f.grant("", "")
	f.check(firstGateHead, "vm", "", "", "")
	f.changeAPI(func(api *runnerGateAPI) {
		api.head = thirdGateHead
		api.createFailure = 0
	})
	f.pass()
	f.grant(thirdGateHead, "vm")
	for range 5 {
		f.now = f.now.Add(6 * time.Minute)
		f.pass()
	}
	f.check(firstGateHead, "vm", "success", "gate report", initialGateHead)
	f.check(firstGateHead, "zz", "", "", "")
	f.check(thirdGateHead, "vm", "", "", "")
}

// Reject separate GitHub check checkpoints for two WorkItems sharing the same
// head and gate, and opposing writes on every later reconcile.
func TestRunnerGateSharesPublicationAcrossItems(t *testing.T) {
	f := setupRunnerGate(t, runnerGatePaths)
	f.run(initialGateHead, "vm", "pass")
	other := controlplane.IssueKey(issueNumber + 1)
	if _, err := f.store.Write(t.Context(), other, controlplane.Change{
		Phase: "admitted",
		Data:  json.RawMessage(`{"issue":8}`),
		Cause: "admitted",
	}); err != nil {
		t.Fatal(err)
	}
	selectItem := func(issue, pr int) {
		f.key = controlplane.IssueKey(issue)
		f.changeAPI(func(api *runnerGateAPI) { api.issue, api.pr = issue, pr })
	}
	selectItem(issueNumber+1, 42)
	f.run(initialGateHead, "vm", "fail")
	for range 2 {
		selectItem(issueNumber, 41)
		f.pass()
		selectItem(issueNumber+1, 42)
		f.pass()
	}
	f.grant("", "")
	f.check(initialGateHead, "vm", "failure", "gate report", "")
	f.changeAPI(func(api *runnerGateAPI) {
		if api.creates != 1 || api.updates != 1 {
			t.Fatalf("shared check made %d creates and %d updates", api.creates, api.updates)
		}
	})
}

// Reject losing either the direct report or the carried run head depending on
// publication order, creating duplicate checks, or rewriting settled evidence.
func TestRunnerGateSharedPassKeepsDirectAndCarriedEvidence(t *testing.T) {
	for _, order := range []string{"direct first", "carry first"} {
		t.Run(order, func(t *testing.T) {
			f := setupRunnerGate(t, runnerGatePaths, "shell", "shell")
			other := controlplane.IssueKey(issueNumber + 1)
			if _, err := f.store.Write(t.Context(), other, controlplane.Change{
				Phase: "admitted",
				Data:  json.RawMessage(`{"issue":8}`),
				Cause: "admitted",
			}); err != nil {
				t.Fatal(err)
			}
			selectItem := func(issue, pr int, head string) {
				f.key = controlplane.IssueKey(issue)
				f.changeAPI(func(api *runnerGateAPI) { api.issue, api.pr, api.head = issue, pr, head })
			}
			selectItem(issueNumber+1, 42, initialGateHead)
			f.run(initialGateHead, "vm", "pass")
			var creates, updates int
			f.changeAPI(func(api *runnerGateAPI) { creates, updates = api.creates, api.updates })
			direct := func() {
				selectItem(issueNumber, 41, firstGateHead)
				f.pass()
				lease := f.grant(firstGateHead, "vm")
				result := &controlplane.AttemptResult{
					Outcome: measures.OutcomeDone,
					Gate: &controlplane.GateResult{
						Status:      "pass",
						Environment: "gate-shell-on-a-different-system",
						Report:      json.RawMessage(`{"status":"pass","summary":"direct report","failures":[]}`),
					},
				}
				if leases := f.sync(controlplane.AttemptReport{ID: lease.ID, Generation: lease.Generation, Result: result}); len(leases) != 0 {
					t.Fatalf("leased a second run before settlement: %+v", leases)
				}
				f.pass()
				f.state(lease, measures.StateSettled)
			}
			carry := func() {
				selectItem(issueNumber+1, 42, firstGateHead)
				f.pass()
				f.grant("", "")
			}
			if order == "direct first" {
				direct()
				carry()
			} else {
				carry()
				f.check(firstGateHead, "vm", "success", "gate report", initialGateHead)
				direct()
			}
			f.check(firstGateHead, "vm", "success", "direct report", "")
			f.changeAPI(func(api *runnerGateAPI) {
				for _, check := range api.checks {
					if check.Head == firstGateHead && check.Name == "vm" &&
						(check.Output.Title != "vm pass" || !strings.Contains(check.Output.Summary, "Also carried from "+initialGateHead+".")) {
						t.Fatalf("shared check lost direct or carried evidence: %+v", check)
					}
				}
				if api.creates != creates+1 || api.updates != updates+1 {
					t.Fatalf("shared head made %d creates and %d updates", api.creates-creates, api.updates-updates)
				}
				updates = api.updates
			})
			selectItem(issueNumber, 41, firstGateHead)
			f.pass()
			carry()
			f.changeAPI(func(api *runnerGateAPI) {
				if api.creates != creates+1 || api.updates != updates {
					t.Fatalf("settled evidence made %d more creates and %d more updates", api.creates-creates-1, api.updates-updates)
				}
			})
		})
	}
}

func TestRunnerGateCheckSummarySeparatesCarriedHeads(t *testing.T) {
	attempt := controlplane.AttemptRecord{
		Grant: controlplane.Grant{StartHead: thirdGateHead, Inputs: controlplane.LeaseInputs{KindInputs: &controlplane.GateRun{Name: "vm"}}},
		GateResult: &controlplane.GateResult{
			Status: "pass",
			Report: json.RawMessage(`{"status":"pass","summary":"gate report","failures":[]}`),
		},
	}
	state, err := gateCheckState(thirdGateHead, attempt, []string{initialGateHead, firstGateHead})
	if err != nil {
		t.Fatal(err)
	}
	want := "gate report\n\nAlso carried from " + initialGateHead + ".\n\nAlso carried from " + firstGateHead + "."
	if state.Summary != want {
		t.Fatalf("summary = %q, want %q", state.Summary, want)
	}
}

// Reject posting when the head cannot run gates, even though every gate
// would otherwise require a lease.
func TestRunnerGateNeedsAdmittedOpenHead(t *testing.T) {
	f := setupRunnerGate(t, runnerGatePaths)
	f.material = false
	f.pass()
	f.grant("", "")
	f.material = true
	f.changeAPI(func(api *runnerGateAPI) { api.state = "CLOSED" })
	f.pass()
	// Rule 4 may post a role job. It must post no gate job.
	for _, lease := range f.sync() {
		if lease.Kind() == controlplane.KindGate {
			t.Fatalf("closed PR leased a gate: %+v", lease)
		}
	}
	f.changeAPI(func(api *runnerGateAPI) {
		if len(api.compared) != 0 || api.creates != 0 {
			t.Fatalf("closed or unadmitted PR read paths or created checks: %v, %d", api.compared, api.creates)
		}
	})
}

// Reject hot retries and leasing the next gate before the current error is
// resolved. A pass under a new definition allows the next gate to run.
func TestRunnerGateRetryAndNextGate(t *testing.T) {
	cfg := runnerGateWithSecond
	f := setupRunnerGate(t, cfg)
	f.pass()
	first := f.grant(initialGateHead, "vm")
	f.finish(first, "")
	f.pass()
	ended := f.state(first, measures.StateSettled).Ended
	f.now = ended
	delay := f.pass()
	f.grant("", "")
	if delay < 48*time.Second || delay > time.Minute {
		t.Fatalf("first retry waits %v", delay)
	}
	f.now = ended.Add(delay - time.Second)
	if after := f.pass(); after != time.Second {
		t.Fatalf("retry deadline moved, remaining delay %v", after)
	}
	f.grant("", "")
	f.now = ended.Add(delay)
	f.pass()
	retry := f.grant(initialGateHead, "vm")
	f.finish(retry, "error")
	f.pass()
	f.check(initialGateHead, "vm", "failure", "environment unavailable", "")
	f.pass()
	f.grant("", "")

	// A new definition on the same head replaces the old check's result.
	if err := f.store.RecordTarget([]byte(strings.ReplaceAll(cfg, `["vm"]`, `["changed"]`)), "new-config"); err != nil {
		t.Fatal(err)
	}
	f.run(initialGateHead, "vm", "pass")
	f.check(initialGateHead, "vm", "success", "gate report", "")
	f.run(initialGateHead, "zz", "pass")
	f.pass()
	f.grant("", "")
}
