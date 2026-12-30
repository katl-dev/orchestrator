package delivery_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject saving the push error when its own deadline expired, and repeating a
// push within one call.
func TestPendingPushDeadlineLeavesNoError(t *testing.T) {
	f := newFixture(t, &githubtest.State{})
	head := f.stage("")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "push-log")
	const stall = `#!/bin/sh
while [ "$#" -gt 0 ] && [ "$1" != push ]; do
	shift
done
if [ "$#" -gt 0 ]; then
	printf '%s\n' "$3" >> "$KINDLING_TEST_PUSH_LOG" || exit 1
	exec sleep 30
fi
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(stall), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_PUSH_LOG", log)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := f.d.Push(ctx, 7, nil); err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("stalled push returned %v with context error %v, want deadline", err, ctx.Err())
	}

	if doc := f.document(); doc.Push == nil || doc.Push.Error != "" {
		t.Fatalf("timed-out push = %+v, want pending with no error", doc.Push)
	}
	got, err := os.ReadFile(log)
	if want := head + ":refs/heads/" + issue.BranchName(7) + "\n"; err != nil || string(got) != want {
		t.Fatalf("push log = %q (%v), want %q", got, err, want)
	}
}
