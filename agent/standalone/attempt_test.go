package standalone_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/agent/fake/replaytest"
	"github.com/katl-dev/orchestrator/agent/standalone"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

const validReview = `{"summary":"Ready to merge.","findings":[],"open_decision":null}`

func reviewer(t *testing.T) *roles.Template {
	t.Helper()
	tmpl, err := roles.Load("reviewer")
	if err != nil {
		t.Fatal(err)
	}
	return tmpl
}

func buildFakeHarness(t *testing.T) string {
	t.Helper()
	// Deliberate duplication: TestFakeHarness in agent/fake/fake_test.go and
	// buildHarness in runner/e2e_test.go also build the fake executable.
	// Share a test helper when the build needs common setup beyond one go build.
	bin := filepath.Join(t.TempDir(), "fake-harness")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../fake/cmd/fake-harness")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake harness: %v\n%s", err, output)
	}
	return bin
}

// A post-exit spend check hangs against the paused fake. A decoder that accepts
// a result without validation incorrectly succeeds on a fake whose end gives no continuation.
func TestRunFake(t *testing.T) {
	bin := buildFakeHarness(t)
	for _, tc := range []struct {
		name    string
		role    string
		result  string
		pause   int
		spend   float64
		runtime time.Duration
		end     agent.EndReason
		wantErr string
	}{
		{name: "valid", result: validReview, end: agent.EndDone},
		{
			name: "planner journey only",
			role: "planner",
			result: rolestest.Planner(map[string]any{
				"status":  "journey",
				"steps":   nil,
				"risk":    nil,
				"journey": json.RawMessage(`{"goal":"Install a node","nodes":"1","config":"One installer","before":null,"steps":[],"expect":["The node is ready"],"try":["Check again","Reboot"],"mode":"exploratory"}`),
			}),
			end: agent.EndDone,
		},
		{name: "implementer with no journey", role: "implementer", result: rolestest.Implementer(nil), end: agent.EndDone},
		{name: "invalid without resume", result: `{}`, end: agent.EndFailed},
		// A replay-compatible adapter can emit a result slot for JSON null.
		{name: "null answer", result: `null`, wantErr: "harness finished without a result"},
		{name: "spend during stream", result: validReview, pause: 1, spend: 1, end: agent.EndLimit},
		{name: "runtime with blocked stream", result: validReview, pause: 1, runtime: 250 * time.Millisecond, end: agent.EndTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := fmt.Appendf(nil, "{\"Kind\":\"usage\",\"UsageDelta\":{\"Input\":2000000}}\n{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\"}\n", tc.result)
			h := fake.New(bin, script)
			if tc.pause > 0 {
				h = h.WithPause(tc.pause, filepath.Join(dir, "unreleased"))
			}

			role := tc.role
			if role == "" {
				role = "reviewer"
			}
			tmpl, err := roles.Load(role)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			report, err := standalone.Run(ctx, standalone.Attempt{
				Harness:   h,
				ModelID:   "model",
				Template:  tmpl,
				Dir:       dir,
				LaunchDir: dir,
				Prices:    map[string]agent.Price{"model": {Input: 1}},
				Spend:     tc.spend,
				Runtime:   tc.runtime,
			})
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr || report.Turns != 1 {
					t.Fatalf("report = %+v, error = %v, want %q in one turn", report, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if report.End != tc.end || report.Turns != 1 {
				t.Fatalf("report = %+v, want %s in one turn", report, tc.end)
			}
			if tc.end != agent.EndTimeout && (report.Cost != 2 || report.Usage["model"] != (agent.Tokens{Input: 2e6})) {
				t.Errorf("cost and usage = %v and %+v", report.Cost, report.Usage)
			}
			if tc.end == agent.EndDone {
				if err := tmpl.Validate(report.Result, roles.Context{}); err != nil {
					t.Error(err)
				}
			} else if report.Result != nil {
				t.Error("unsuccessful attempt returned a result")
			}
			if tc.end == agent.EndFailed && len(report.Problems) == 0 {
				t.Error("invalid result has no problems")
			}
		})
	}
	for _, role := range []string{"reviewer", "risky-change-reviewer"} {
		t.Run(role+" cosmetic edit repair", func(t *testing.T) {
			testCosmeticEditRepair(t, bin, role)
		})
	}
}

// Without head validation, a bad location or quote would pass on the first turn.
func testCosmeticEditRepair(t *testing.T, bin, role string) {
	tmpl, err := roles.Load(role)
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	head := filepath.Join(parent, "head")
	if err := os.Mkdir(head, 0o700); err != nil {
		t.Fatal(err)
	}
	const content = "n := count(items)\n\treturn n  \n"
	replaytest.Write(t, filepath.Join(head, "main.go"), []byte(content), 0o600)
	replaytest.Write(t, filepath.Join(parent, "outside.go"), []byte(content), 0o600)
	if err := os.Symlink("../outside.go", filepath.Join(head, "escape.go")); err != nil {
		t.Fatal(err)
	}

	const valid = `{"summary":"One naming nit.","findings":[{"question":"defect","at":{"path":"main.go","line":2},"origin":"change","trigger":"none","consequence":"cosmetic","effect":"The comment is vague.","on_main":"The code has a clearer comment.","elsewhere":[],"evidence":"The return line lacks context.","edit":[{"at":{"path":"main.go","line":2},"text":"return n","replace":["return n // total items"]}],"title":"Clarify the return value","done_when":"The comment names the total.","carries":null}],"open_decision":null}`
	const validEdit = `"edit":[{"at":{"path":"main.go","line":2},"text":"return n"`
	const resume = agent.Session("repair")
	for _, tc := range []struct {
		name, original, replacement string
	}{
		{"wrong quote", validEdit, strings.Replace(validEdit, `"return n"`, `"return m"`, 1)},
		{"traversal", validEdit, strings.Replace(validEdit, "main.go", "../outside.go", 1)},
		{"escaping symlink", validEdit, strings.Replace(validEdit, "main.go", "escape.go", 1)},
		{"insertion past trailing newline", validEdit, `"edit":[{"at":{"path":"main.go","line":3},"text":null`},
		{"missing finding file", `"path":"main.go"`, `"path":"missing.go"`},
		{"finding line past the end", `"line":2`, `"line":3`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := strings.Replace(valid, tc.original, tc.replacement, 1)
			fresh := fmt.Appendf(nil, "{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\",\"Resume\":%q}\n", invalid, resume)
			repaired := fmt.Appendf(nil, "{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\"}\n", valid)
			report, err := standalone.Run(t.Context(), standalone.Attempt{
				Harness:   fake.New(bin, fresh).WithResume(resume, repaired),
				ModelID:   "model",
				Template:  tmpl,
				Dir:       head,
				LaunchDir: t.TempDir(),
				Runtime:   5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			if report.End != agent.EndDone || report.Turns != 2 || string(report.Result) != valid {
				t.Fatalf("report = %+v, want the corrected result on turn two", report)
			}
		})
	}
}

// An open of a FIFO without O_NONBLOCK hangs before the file type can be checked.
func TestRunRepairsFIFOReview(t *testing.T) {
	bin := buildFakeHarness(t)
	dir := t.TempDir()
	if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	const invalid = `{"summary":"One finding.","findings":[{"question":"defect","at":{"path":"pipe","line":1},"origin":"change","trigger":"none","consequence":"cosmetic","effect":"The comment is vague.","on_main":"The code has a clearer comment.","elsewhere":[],"evidence":"The return line lacks context.","edit":[{"at":{"path":"pipe","line":1},"text":"return n","replace":["return n // total items"]}],"title":"Clarify the return value","done_when":"The comment names the total.","carries":null}],"open_decision":null}`
	const resume = agent.Session("repair")
	fresh := fmt.Appendf(nil, "{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\",\"Resume\":%q}\n", invalid, resume)
	repaired := fmt.Appendf(nil, "{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\"}\n", validReview)
	h := &repairRecordingHarness{Harness: fake.New(bin, fresh).WithResume(resume, repaired)}
	report, err := standalone.Run(t.Context(), standalone.Attempt{
		Harness:   h,
		ModelID:   "model",
		Template:  reviewer(t),
		Dir:       dir,
		LaunchDir: dir,
		Runtime:   5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.End != agent.EndDone || report.Turns != 2 || string(report.Result) != validReview {
		t.Fatalf("report = %+v, want the corrected result on turn two", report)
	}
	for _, path := range []string{"findings[0].at", "findings[0].edit[0].at"} {
		if !strings.Contains(h.repair, path+": file is missing from the head or is empty") {
			t.Fatalf("repair brief = %q, want a problem at %s", h.repair, path)
		}
	}
}

// An oversized Prose value has the schema's JSON type. The constructor must
// reject it even when the adapter advertises native structured output.
func TestRunRepairsTypedResult(t *testing.T) {
	bin := replaytest.Build(t, "../fake/cmd/replay-harness")
	for _, h := range []struct {
		name, session, model string
		usage                agent.Tokens
		cap                  float64
	}{
		{
			"claude",
			"11b70ecf-ae2c-4d2a-aba6-fc4c651a87e3",
			"claude-haiku-5-5",
			agent.Tokens{Input: 6, Output: 508, CacheRead: 65973, CacheWriteLong: 33379},
			470,
		},
		{
			"codex",
			"01a23cc5-a297-79f2-9993-e9211bc07e1d",
			"codex-model",
			agent.Tokens{Input: 31765, Output: 48, CacheRead: 25856},
			40,
		},
	} {
		for _, tc := range []struct {
			name, repairSummary string
			end                 agent.EndReason
		}{
			{name: "valid repair", end: agent.EndDone},
			{name: "invalid repair", repairSummary: strings.Repeat("y", 2001), end: agent.EndFailed},
			{name: "cumulative spend", end: agent.EndLimit},
		} {
			t.Run(h.name+"/"+tc.name, func(t *testing.T) {
				dir := replaytest.Install(t, bin, h.name)
				replaytest.Turn(t, dir, h.name, "run", 1, strings.Repeat("x", 2001))
				replaytest.Turn(t, dir, h.name, "resume", 2, tc.repairSummary)
				harnesses, err := standalone.Harnesses(os.Getenv)
				if err != nil {
					t.Fatal(err)
				}
				tmpl := reviewer(t)
				a := standalone.Attempt{
					Harness:   harnesses[h.name],
					Profile:   agent.Profile{Harness: h.name, Effort: "medium"},
					ModelID:   h.model,
					Template:  tmpl,
					Dir:       dir,
					LaunchDir: dir,
					Runtime:   5 * time.Second,
					Prices:    map[string]agent.Price{h.model: {Output: 1e6}},
				}
				if tc.end == agent.EndLimit {
					a.Spend = h.cap
				}
				report, err := standalone.Run(t.Context(), a)
				if err != nil {
					t.Fatal(err)
				}
				if report.End != tc.end || report.Turns != 2 {
					t.Fatalf("report = %+v, want %s in two turns", report, tc.end)
				}
				if tc.end == agent.EndLimit {
					if report.Cost <= a.Spend {
						t.Errorf("cost %v should exceed cap %v", report.Cost, a.Spend)
					}
				} else if !maps.Equal(report.Usage, map[string]agent.Tokens{h.model: h.usage}) ||
					report.Cost != float64(h.usage.Output) {
					t.Errorf("cost and usage = %v and %+v, want recorded totals %+v", report.Cost, report.Usage, h.usage)
				}

				if tc.end == agent.EndDone {
					if err := tmpl.Validate(report.Result, roles.Context{}); err != nil {
						t.Error(err)
					}
				} else if report.Result != nil || len(report.Problems) != 1 || !strings.HasPrefix(report.Problems[0], "summary:") {
					t.Errorf("rejected result report = %+v", report)
				}

				var argv []string
				if err := json.Unmarshal(read(t, dir, "2.argv.json"), &argv); err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(argv, h.session) {
					t.Errorf("repair did not resume session %q", h.session)
				}
				if got := string(read(t, dir, "2.stdin")); !strings.Contains(got, "summary:") ||
					!strings.Contains(got, "whole result") {
					t.Errorf("repair brief = %q", got)
				}
				if _, err := os.Stat(filepath.Join(dir, "3.argv.json")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("third launch record stat = %v, want nonexistent", err)
				}
			})
		}
	}
}

type repairRecordingHarness struct {
	*fake.Harness
	repair string
}

func (h *repairRecordingHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	if spec.Resume != nil {
		h.repair = spec.Brief
	}
	return h.Harness.Prepare(spec)
}

// Skipping Planner rules would accept the glob without a repair turn. A lookup
// would reject the proposed new file even after the spelling was corrected.
func TestRunPlannerRepairsPaths(t *testing.T) {
	bin := buildFakeHarness(t)
	template, err := roles.Load("planner")
	if err != nil {
		t.Fatal(err)
	}
	const session = agent.Session("planner-repair")
	script := func(result string) []byte {
		return fmt.Appendf(nil, "{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\",\"Resume\":%q}\n", result, session)
	}
	invalid := rolestest.Planner(map[string]any{"paths": []string{"tests/new parser case.go", "tests/*.go"}})
	valid := rolestest.Planner(map[string]any{"paths": []string{"tests/new parser case.go", "parser.go"}})
	harness := &repairRecordingHarness{Harness: fake.New(bin, script(invalid)).WithResume(session, script(valid))}
	dir := t.TempDir()
	report, err := standalone.Run(t.Context(), standalone.Attempt{
		Harness:   harness,
		ModelID:   "model",
		Template:  template,
		Dir:       dir,
		LaunchDir: dir,
		Runtime:   5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(harness.repair, "- paths[1]:") {
		t.Errorf("repair brief = %q, want a problem at paths[1]", harness.repair)
	}
	if report.End != agent.EndDone || report.Turns != 2 || string(report.Result) != valid {
		t.Errorf("report = %+v, want done with the corrected ordered paths in two turns", report)
	}
}

// Dropping the attempt's context would reject valid record citations and miss
// a draft count above the configured cap but within the template's limit.
func TestRunWashupRepairsInvalidDrafts(t *testing.T) {
	bin := buildFakeHarness(t)
	tmpl, err := roles.Load("washup")
	if err != nil {
		t.Fatal(err)
	}
	const draft = `{"key":"fix-ci-wait","kind":"task","title":"Fix the CI wait","body":"The same check stalled across changes.","workflow":null,"priority":"priority/p1","evidence":[12,13],"mode":"plan","reason":null}`
	result := func(drafts ...string) string {
		return `{"status":"done","need":null,"drafts":[` + strings.Join(drafts, ",") + `]}`
	}
	valid := result(draft)
	const session agent.Session = "washup-session"
	script := func(result string, resume agent.Session) []byte {
		return fmt.Appendf(nil, "{\"Kind\":\"result\",\"Result\":%s}\n{\"Kind\":\"end\",\"End\":\"done\",\"Resume\":%q}\n", result, resume)
	}
	for _, tc := range []struct {
		name, first, path string
	}{
		{name: "valid first result", first: valid},
		{name: "one cited item", first: strings.Replace(valid, "[12,13]", "[12]", 1), path: "drafts[0].evidence"},
		{name: "repeated citation", first: strings.Replace(valid, "[12,13]", "[12,12]", 1), path: "drafts[0].evidence"},
		{name: "outside the record", first: strings.Replace(valid, "[12,13]", "[12,14]", 1), path: "drafts[0].evidence[1]"},
		{name: "above the configured cap", first: result(draft, strings.Replace(draft, "fix-ci-wait", "fix-review-wait", 1)), path: "drafts"},
		{name: "highest priority", first: strings.Replace(valid, "priority/p1", "priority/p0", 1), path: "drafts[0].priority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			h := &repairRecordingHarness{Harness: fake.New(bin, script(tc.first, session)).WithResume(session, script(valid, session))}
			report, err := standalone.Run(t.Context(), standalone.Attempt{
				Harness:   h,
				ModelID:   "model",
				Template:  tmpl,
				Dir:       dir,
				LaunchDir: dir,
				Runtime:   5 * time.Second,
				Context:   roles.Context{Record: []int{12, 13}, Priorities: []string{"priority/p0", "priority/p1"}, DraftCap: 1},
			})
			if err != nil {
				t.Fatal(err)
			}
			wantTurns := 1
			if tc.path != "" {
				wantTurns = 2
				if !strings.Contains(h.repair, "- "+tc.path+":") {
					t.Errorf("repair brief = %q, want a problem at %s", h.repair, tc.path)
				}
			}
			if report.End != agent.EndDone || report.Turns != wantTurns || string(report.Result) != valid {
				t.Errorf("report = %+v, want done with a valid result in %d turns", report, wantTurns)
			}
		})
	}
}

func read(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
