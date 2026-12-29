package fake_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/conformance"
	"github.com/katl-dev/orchestrator/agent/fake"
)

func TestFakeHarness(t *testing.T) {
	// Deliberate duplication: buildFakeHarness in agent/standalone/attempt_test.go
	// and buildHarness in runner/e2e_test.go also build the fake executable.
	// Share a test helper when the build needs common setup beyond one go build.
	executable := filepath.Join(t.TempDir(), "fake-harness")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", executable, "./cmd/fake-harness")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake harness: %v\n%s", err, output)
	}

	for _, test := range []struct {
		name   string
		web    bool
		webArg string
		want   []agent.Event
	}{
		{
			name:   "done",
			web:    true,
			webArg: "-web=true",
			want: []agent.Event{
				{Kind: agent.EventSession, Session: "scripted-session"},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{Input: 11, Output: 3, CacheRead: 7, CacheWriteShort: 5}}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadStart, ModelID: "model-a", Tokens: agent.Tokens{Input: 11, CacheRead: 7, CacheWriteShort: 5}}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-b", Tokens: agent.Tokens{Input: 4, Output: 1, CacheRead: 6, CacheWriteShort: 2}}},
				{Kind: agent.EventCompaction, Compaction: agent.Compaction{Count: 1, Summary: "scripted summary"}},
				{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: agent.Tokens{Input: 13, Output: 11, CacheRead: 10, CacheWriteShort: 14}}},
				{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadCompaction, ModelID: "model-a", Tokens: agent.Tokens{Input: 2, CacheRead: 3, CacheWriteShort: 9}}},
				{Kind: agent.EventResult, Result: json.RawMessage(`{"status":"done"}`)},
				{Kind: agent.EventEnd, End: agent.EndDone},
			},
		},
		{
			name:   "failed",
			webArg: "-web=false",
			want: []agent.Event{
				{Kind: agent.EventSession, Session: "failed-session"},
				{Kind: agent.EventEnd, End: agent.EndFailed},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := readScript(t, test.name)
			harness := fake.New(executable, script)
			launch, err := harness.Prepare(agent.Spec{LaunchDir: t.TempDir(), Web: test.web})
			if err != nil {
				t.Fatal(err)
			}
			if len(launch.Argv) < 2 || launch.Argv[len(launch.Argv)-1] != test.webArg {
				t.Fatalf("launch arguments = %q, want final argument %q", launch.Argv, test.webArg)
			}

			stream := runScript(t, launch)
			if !bytes.Equal(stream, script) {
				t.Fatalf("fake harness replayed %q, want %q", stream, script)
			}

			conformance.Check(t, harness, nil, stream, test.want)
		})
	}
	t.Run("files", func(t *testing.T) { checkFiles(t, executable) })
	t.Run("refused files", func(t *testing.T) { checkRefusedFiles(t, executable) })
	t.Run("refused tool", func(t *testing.T) { checkRefusedTool(t, executable) })
	t.Run("resume", func(t *testing.T) { checkResume(t, executable) })
}

func readScript(t *testing.T, name string) []byte {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("testdata", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return script
}

func scriptCommand(t *testing.T, launch agent.Launch) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), launch.Argv[0], launch.Argv[1:]...)
	cmd.Dir = t.TempDir()
	cmd.Env = launch.Env
	cmd.Stdin = bytes.NewReader(launch.Stdin)
	return cmd
}

func runScript(t *testing.T, launch agent.Launch) []byte {
	t.Helper()
	stream, err := scriptCommand(t, launch).Output()
	if err != nil {
		t.Fatalf("run fake harness: %v", err)
	}
	return stream
}

func checkFiles(t *testing.T, executable string) {
	worktree := t.TempDir()
	output := filepath.Join(t.TempDir(), "role=output")
	if err := os.Mkdir(output, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"keep.go", "old.go", "edit.go"} {
		if err := os.WriteFile(filepath.Join(worktree, name), []byte("package before\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := readScript(t, "files")
	harness := fake.New(executable, script)
	launch, err := harness.Prepare(agent.Spec{
		LaunchDir: t.TempDir(),
		Dirs:      []agent.Dir{{Path: worktree, Access: agent.Write}, {Path: output, Access: agent.Write}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := runScript(t, launch)
	checkContents(t, filepath.Join(worktree, "keep.go"), "package before\n")
	checkContents(t, filepath.Join(worktree, "edit.go"), "package edited\n")
	checkContents(t, filepath.Join(worktree, "sub", "new.go"), "package created\n")
	checkAbsent(t, filepath.Join(worktree, "old.go"))
	checkAbsent(t, filepath.Join(worktree, "plan.md"))
	checkContents(t, filepath.Join(output, "plan.md"), "# Scripted plan\n")
	if bytes.Contains(stream, []byte(`"Kind":"file"`)) {
		t.Errorf("stdout includes a file step: %q", stream)
	}
	conformance.Check(t, harness, nil, stream, []agent.Event{
		{Kind: agent.EventResult, Result: json.RawMessage(`{"status":"done","commit":{"subject":"Edit the worktree","body":"Apply the scripted change"}}`)},
		{Kind: agent.EventEnd, End: agent.EndDone},
	})
	if err := harness.Decode(nil, bytes.NewReader(script), func(event agent.Event) error { return nil }); err == nil {
		t.Error("Decode accepted a file step in the event stream")
	}
}

func checkRefusedFiles(t *testing.T, executable string) {
	for _, test := range []struct {
		name string
		path string
		dir  int
	}{
		{name: "parent traversal", path: "../escape"},
		{name: "absolute path"},
		{name: "symlink traversal", path: "link/escape"},
		{name: "invalid index", path: "escape", dir: 2},
		{name: "read-only directory", path: "escape", dir: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			outside := t.TempDir()
			worktree := filepath.Join(outside, "worktree")
			if err := os.Mkdir(worktree, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("..", filepath.Join(worktree, "link")); err != nil {
				t.Fatal(err)
			}
			readonly := t.TempDir()
			path := test.path
			if path == "" {
				path = filepath.Join(outside, "escape")
			}
			encodedPath, err := json.Marshal(path)
			if err != nil {
				t.Fatal(err)
			}
			script := fmt.Appendf(nil, "{\"Kind\":\"file\",\"File\":{\"Dir\":%d,\"Path\":%s,\"Contents\":\"refused\"}}\n", test.dir, encodedPath)
			script = append(script, readScript(t, "failed")...)
			harness := fake.New(executable, script)
			launchDir := t.TempDir()
			launch, err := harness.Prepare(agent.Spec{
				LaunchDir: launchDir,
				Dirs:      []agent.Dir{{Path: worktree, Access: agent.Write}, {Path: readonly, Access: agent.ReadOnly}},
			})
			if err != nil {
				t.Fatalf("prepare script: %v", err)
			}
			cmd := scriptCommand(t, launch)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stream, err := cmd.Output()
			if _, ok := err.(*exec.ExitError); !ok || stderr.Len() == 0 {
				t.Fatalf("run error = %v, stderr = %q, want a failed exit with a diagnostic", err, &stderr)
			}
			if bytes.Contains(stream, []byte(`"Kind":"end"`)) {
				t.Errorf("stdout includes end after refused file step: %q", stream)
			}
			for _, dir := range []string{outside, worktree, readonly, cmd.Dir, launchDir} {
				checkAbsent(t, filepath.Join(dir, "escape"))
			}
		})
	}
}

func checkRefusedTool(t *testing.T, executable string) {
	t.Helper()
	const toolLine = `{"Kind":"tool","Tool":{"Name":"read_issue","Arguments":{"number":42}}}` + "\n"
	script := append([]byte(toolLine), readScript(t, "failed")...)
	harness := fake.New(executable, script)
	launch, err := harness.Prepare(agent.Spec{LaunchDir: t.TempDir()})
	if err != nil {
		t.Fatalf("prepare script: %v", err)
	}
	cmd := scriptCommand(t, launch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stream, err := cmd.Output()
	if _, ok := err.(*exec.ExitError); !ok {
		t.Errorf("run error = %v, want a failed exit", err)
	}
	if !strings.Contains(stderr.String(), "tool step requires a declared server") {
		t.Errorf("stderr = %q, want a missing tool server diagnostic", stderr.String())
	}
	if len(stream) != 0 {
		t.Errorf("stdout = %q, want empty output after refused tool step", stream)
	}

	emitted := false
	if err := harness.Decode(nil, strings.NewReader(toolLine), func(agent.Event) error {
		emitted = true
		return nil
	}); err == nil {
		t.Error("Decode accepted a tool step in the event stream")
	}
	if emitted {
		t.Error("Decode emitted an event for a tool step")
	}
}

func checkResume(t *testing.T, executable string) {
	ref := agent.Session("round-2")
	fresh := readScript(t, "fresh")
	resumed := readScript(t, "resumed")
	registered := bytes.Clone(resumed)
	harness := fake.New(executable, fresh).WithResume(ref, registered)
	clear(registered)
	if !harness.Capabilities().Resume {
		t.Fatal("fake harness does not advertise resume")
	}
	worktree := t.TempDir()
	spec := agent.Spec{LaunchDir: t.TempDir(), Dirs: []agent.Dir{{Path: worktree, Access: agent.Write}}}
	launch, err := harness.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	stream := runScript(t, launch)
	checkReplay(t, stream, fresh)
	checkContents(t, filepath.Join(worktree, "broken.txt"), "broken\n")
	tokens := agent.Tokens{Input: 5}
	usage := agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{ModelID: "model-a", Tokens: tokens}}
	conformance.Check(t, harness, nil, stream, []agent.Event{
		usage,
		{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadStart, ModelID: "model-a", Tokens: tokens}},
		{Kind: agent.EventEnd, End: agent.EndFailed, Resume: &ref},
	})
	if err := harness.Decode(nil, bytes.NewReader(stream), func(event agent.Event) error {
		if event.Kind == agent.EventEnd {
			spec.Resume = event.Resume
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if spec.Resume == nil || *spec.Resume != ref {
		t.Fatalf("expected continuation reference %q in the fresh End event", ref)
	}

	continuation, err := harness.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	args := continuation.Argv
	if len(args) < 2 || args[len(args)-2] != "-resume" || args[len(args)-1] != string(ref) {
		t.Errorf("resume arguments = %q, want -resume %s", continuation.Argv, ref)
	}
	stream = runScript(t, continuation)
	checkReplay(t, stream, resumed)
	checkContents(t, filepath.Join(worktree, "broken.txt"), "fixed\n")
	conformance.Check(t, harness, spec.Resume, stream, []agent.Event{
		usage,
		{Kind: agent.EventLoad, Load: agent.Load{Kind: agent.LoadResume, ModelID: "model-a", Tokens: tokens}},
		{Kind: agent.EventEnd, End: agent.EndDone},
	})
	repeated, err := harness.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(repeated, continuation) {
		t.Errorf("repeated Prepare = %+v, want %+v", repeated, continuation)
	}
	// A caller may edit a Launch or configure a different script for the same reference.
	clear(continuation.Stdin)
	replacement := harness.WithResume(ref, fresh)
	replaced, err := replacement.Prepare(spec)
	if err != nil || !bytes.Equal(replaced.Stdin, fresh) {
		t.Fatalf("replacement script = %q, error = %v", replaced.Stdin, err)
	}
	original, err := harness.Prepare(spec)
	if err != nil || !bytes.Equal(original.Stdin, resumed) {
		t.Fatalf("original script = %q, error = %v", original.Stdin, err)
	}
	unknown := agent.Session("unregistered")
	spec.Resume = &unknown
	if _, err := harness.Prepare(spec); err == nil {
		t.Error("Prepare accepted an unregistered resume reference")
	}
}

func checkReplay(t *testing.T, stream, script []byte) {
	t.Helper()
	_, events, _ := bytes.Cut(script, []byte("\n")) // The first line is the file step.
	if !bytes.Equal(stream, events) {
		t.Errorf("replayed %q, want %q", stream, events)
	}
}

func checkContents(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Errorf("%s contains %q, want %q", path, data, want)
	}
}

func checkAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s must be absent, stat error = %v", path, err)
	}
}
