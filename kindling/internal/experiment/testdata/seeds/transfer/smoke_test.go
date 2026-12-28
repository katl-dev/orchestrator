package main_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestPublicStatus(t *testing.T) {
	// Reject a seed that cannot query an empty queue through its command.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	bin := filepath.Join(t.TempDir(), "transfer")
	if output, err := exec.CommandContext(ctx, "go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build = %q, %v", output, err)
	}
	cmd := exec.CommandContext(ctx, bin, t.TempDir(), "status", "example")
	output, err := cmd.CombinedOutput()
	if err != nil || string(output) != "missing\n" {
		t.Fatalf("status = %q, %v", output, err)
	}
}
