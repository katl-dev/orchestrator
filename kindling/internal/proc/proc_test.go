package proc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const termHelperEnv = "KINDLING_PROC_TERM_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(termHelperEnv) != "1" {
		os.Exit(m.Run())
	}

	ctx, stop := TermContext(context.Background())
	defer stop()
	probe := Command(ctx, "sleep", "30")
	if err := probe.Start(); err != nil {
		panic(err)
	}
	fmt.Println(probe.Process.Pid)
	_ = probe.Wait()
}

func TestTermCommandCancelsProbes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := TermCommand(ctx, os.Args[0])
	cmd.Env = append(os.Environ(), termHelperEnv+"=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	probe, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}

	stopped := time.Now()
	cancel()
	err = cmd.Wait()
	elapsed := time.Since(stopped)
	waitForProcessToStop(t, probe, probe)
	if elapsed >= cmd.WaitDelay/2 {
		t.Errorf("check took %s to exit after cancellation, wait delay %s", elapsed, cmd.WaitDelay)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("check wait returned %v, want context cancellation", err)
	}
}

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
	waitForProcessToStop(t, grandchild, pgid)
}

func waitForProcessToStop(t *testing.T, pid, pgid int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		// A killed grandchild may linger as a zombie until init reaps it,
		// which signal 0 still reports as present; a process whose group is
		// gone is dead enough, so check the group.
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if gpg, gerr := syscall.Getpgid(pid); gerr != nil || gpg != pgid {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d survived cancellation", pid)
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
