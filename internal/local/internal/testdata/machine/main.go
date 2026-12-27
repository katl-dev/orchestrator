// The machine fixture implements the commands local mode calls on the runner host.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	args := os.Args[1:]
	var err error
	switch filepath.Base(os.Args[0]) {
	case "nix":
		err = nix(args)
	case "systemd-run":
		err = start(args)
	case "systemctl":
		err = control(args[1:]) // Skip --user.
	default:
		err = serve(args)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func unitPath(name string) string {
	return filepath.Join(os.Getenv("LOCAL_TEST_UNITS"), name)
}

func start(args []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, args...)
	// The unit supervisor belongs to a separate session and survives the
	// launcher. Its only pipe to the launcher closes once the unit is recorded.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	ready, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer func() { _ = ready.Close() }()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	var status string
	if err := json.NewDecoder(ready).Decode(&status); err != nil {
		return errors.Join(err, cmd.Wait())
	}
	if status != "" {
		return errors.Join(errors.New(status), cmd.Wait())
	}
	return cmd.Process.Release()
}

func serve(args []string) error {
	err := runUnit(args, func() {
		_ = json.NewEncoder(os.Stdout).Encode("")
		_ = os.Stdout.Close()
		_ = os.Stderr.Close()
	})
	if err != nil {
		// Before readiness, report launch errors through the handshake.
		_ = json.NewEncoder(os.Stdout).Encode(err.Error())
	}
	return err
}

// Deliberate duplication: processUnits.start in runner/units_test.go opens the
// same unit streams. Share that setup if both suites use one unit fixture.
func runUnit(args []string, ready func()) error {
	var name, dir, stdin, stdout, stderr string
	env := []string{}
	separator := slices.Index(args, "--")
	for _, arg := range args[:separator] {
		key, value, _ := strings.Cut(arg, "=")
		switch key {
		case "--unit":
			name = value + ".service"
		case "--working-directory":
			dir = value
		case "--setenv":
			env = append(env, value)
		case "StandardInput":
			stdin = strings.TrimPrefix(value, "file:")
		case "StandardOutput":
			stdout = strings.TrimPrefix(value, "truncate:")
		case "StandardError":
			stderr = strings.TrimPrefix(value, "append:")
		}
	}
	path := unitPath(name)
	// The unit directory reserves the name until reset-failed. The separate
	// start records allow the test to count launches even after reset-failed.
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	in, err := os.Open(stdin)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(stdout, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	log, err := os.OpenFile(stderr, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()

	argv := args[separator+1:]
	for i, arg := range argv {
		argv[i] = strings.ReplaceAll(arg, "$$", "$")
	}
	if slices.Contains(argv, "--clearenv") {
		argv, env = unwrapSandbox(argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, log
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := recordStart(path, cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	ready()
	_ = cmd.Wait()
	exit := cmd.ProcessState.ExitCode()
	// Publish the exit status atomically after the process has finished writing.
	pending := filepath.Join(path, "exit.tmp")
	if err := os.WriteFile(pending, []byte(strconv.Itoa(exit)), 0o600); err != nil {
		return err
	}
	return os.Rename(pending, filepath.Join(path, "exit"))
}

func recordStart(path string, pid int) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".start-")
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(path, "pid"), []byte(strconv.Itoa(pid)), 0o600)
}

// Deliberate duplication: unwrapSandbox in runner/units_test.go unwraps the
// same sandbox argv. Share it if the two fake unit managers share a fixture.
func unwrapSandbox(argv []string) (command, env []string) {
	i := slices.Index(argv, "--clearenv") + 1
	for ; argv[i] == "--setenv"; i += 3 {
		env = append(env, argv[i+1]+"="+argv[i+2])
	}
	if argv[i] != "--" {
		panic(fmt.Sprintf("sandbox argv has %q where its command should start", argv[i]))
	}
	return argv[i+1:], env
}

func control(args []string) error {
	path := unitPath(args[len(args)-1])
	if args[0] == "list-units" {
		names, err := filepath.Glob(path)
		if err != nil {
			return err
		}
		for _, name := range names {
			fmt.Println(filepath.Base(name))
		}
		return nil
	}
	exit, err := os.ReadFile(filepath.Join(path, "exit"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	switch args[0] {
	case "show":
		switch {
		case string(exit) == "0":
			fmt.Print("ActiveState=inactive\nResult=success\nExecMainCode=1\nExecMainStatus=0\n")
		case string(exit) == "-1":
			fmt.Print("ActiveState=failed\nResult=signal\nExecMainCode=2\n")
		case len(exit) != 0:
			fmt.Printf("ActiveState=failed\nResult=exit-code\nExecMainCode=1\nExecMainStatus=%s\n", exit)
		default:
			if _, err := os.Stat(filepath.Join(path, "pid")); err == nil {
				fmt.Print("ActiveState=active\nSubState=running\n")
			}
		}
	case "stop":
		if len(exit) == 0 {
			return stop(path)
		}
	case "reset-failed":
		if len(exit) != 0 {
			return os.RemoveAll(path)
		}
	default:
		return fmt.Errorf("unexpected systemctl %q", args)
	}
	return nil
}

func stop(path string) error {
	data, err := os.ReadFile(filepath.Join(path, "pid"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		return err
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(path, "exit")); err == nil {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("unit %s did not stop", path)
}

// Deliberate duplication: fakeNix in runner/fixtures_test.go models the same
// healthy Nix commands. Share the responses if both suites use one executable.
func nix(args []string) error {
	closure := strings.Fields(os.Getenv("LOCAL_TEST_NIX_CLOSURE"))
	switch args[0] {
	case "--version":
		fmt.Println("nix (Nix) test")
	case "config":
		fmt.Println(`{"sandbox":{"value":true},"accept-flake-config":{"value":false},"system":{"value":"x86_64-linux"}}`)
	case "path-info":
		roots := args[2:]
		if slices.Contains(roots, closure[0]) {
			roots = closure
		}
		fmt.Println(strings.Join(roots, "\n"))
	case "print-dev-env":
		profile := args[slices.Index(args, "--profile")+1]
		if err := os.Remove(profile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Symlink(closure[0], profile); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"variables": map[string]any{
				"PATH": map[string]string{"type": "exported", "value": os.Getenv("LOCAL_TEST_SHELL_PATH")},
			},
		})
	default:
		return fmt.Errorf("unexpected nix %q", args)
	}
	return nil
}
