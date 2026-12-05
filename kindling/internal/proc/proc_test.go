package proc

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A child that shares kindling's process group receives the terminal's Ctrl+C,
// and one killed alone leaves its own children running.
func TestCommandLeadsItsGroupAndCancelKillsDescendants(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := Command(ctx, "sh", "-c", "sleep 30 & echo $!; wait")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	n, err := out.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil {
		t.Fatal(err)
	}

	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if pgid == syscall.Getpgrp() || pgid != cmd.Process.Pid {
		t.Fatalf("child group %d, own group %d: want the child as leader of another group", pgid, syscall.Getpgrp())
	}

	cancel()
	_ = cmd.Wait()

	deadline := time.Now().Add(5 * time.Second)
	for {
		// A killed grandchild may linger as a zombie until init reaps it,
		// which signal 0 still reports as present; a process whose group is
		// gone is dead enough, so check the group.
		err := syscall.Kill(grandchild, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if gpg, gerr := syscall.Getpgid(grandchild); gerr != nil || gpg != pgid {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived cancellation", grandchild)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCommandWithoutCancelRunsToCompletion(t *testing.T) {
	out, err := Command(context.Background(), "echo", "hi").Output()
	if err != nil || string(out) != "hi\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}
