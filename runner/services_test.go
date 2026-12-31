package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

func servicesRoot(t *testing.T) string {
	t.Helper()
	// Use a short parent so a long TMPDIR cannot exhaust the Unix socket path.
	parent, err := os.MkdirTemp("/tmp", "seter-")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "svc")
	t.Cleanup(func() {
		layout := diskLayout{root: parent}
		if err := layout.remove(root); err != nil {
			t.Error(err)
		}
		layout.drain(context.Background())
		if err := os.Remove(filepath.Join(parent, "trash")); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
		if err := os.Remove(parent); err != nil {
			t.Error(err)
		}
	})
	return root
}

// A service tree that is deleted directly never reaches the drain or appears
// in the runner's failure report.
func TestRemoveServicesReportsAndRetriesThroughTrash(t *testing.T) {
	r := removalTestRunner(t)
	const id = "attempt"
	dir := r.layout.servicesDir(id)
	locked := filepath.Join(dir, "locked")
	writeTestFile(t, filepath.Join(locked, "held"), "service state")
	t.Cleanup(func() { _ = makeDirsWritable(dir) })
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}

	if err := waitFor(t, r.removeServices(id)); err != nil {
		t.Fatal(err)
	}
	assertRemovalAbsent(t, dir)
	fault := errors.New("service unlink failed")
	r.layout.unlink = func(path string) error {
		if filepath.Base(path) == "held" {
			return fault
		}
		return os.Remove(path)
	}
	r.layout.drain(t.Context())
	failures := requestOnce(t, r).GetRemovalFailures()
	prefix := filepath.Join(r.layout.root, "trash", "services-"+id+"-")
	if len(failures) != 1 || !strings.HasPrefix(failures[0].GetPath(), prefix) || failures[0].GetReason() != fault.Error() {
		t.Fatalf("service removal failures = %v, want one for %s", failures, prefix)
	}
	path := failures[0].GetPath()
	r.layout.unlink = nil
	makeRemovalDue(&r.layout, path)
	r.layout.drain(t.Context())
	assertRemovalAbsent(t, path)
	if failures := requestOnce(t, r).GetRemovalFailures(); len(failures) != 0 {
		t.Fatalf("service removal failure persisted after retry: %v", failures)
	}
}

// A slow in-place walk must allow another attempt to start services under
// the runner mutex and leave that mutex available to a heartbeat.
func TestServiceRemovalDoesNotBlockStartOrHeartbeat(t *testing.T) {
	r, err := New(Config{
		Root:     servicesRoot(t),
		Services: map[string]Service{"echo": echoService(make(chan Caller, 1))},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	proceed := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	t.Cleanup(func() {
		cancel()
		unblock()
		waitForAttempts(t, r)
		_ = r.db.Close()
	})
	role := &roles.Template{Role: "checker"}
	dir, err := r.startServices(ctx, &apiv1.Lease{Kind: apitransport.KindRole, AttemptId: "first"}, role)
	if err != nil {
		t.Fatal(err)
	}
	if want := r.layout.servicesDir("first"); dir != want {
		t.Fatalf("first service directory = %q, want %q", dir, want)
	}
	held := filepath.Join(dir, "held")
	writeTestFile(t, held, "service state")
	writeTestFile(t, filepath.Join(r.layout.root, "trash"), "force the in-place fallback")
	walking := make(chan struct{})
	r.layout.unlink = func(path string) error {
		if path == held {
			close(walking)
			<-proceed
		}
		return os.Remove(path)
	}
	releasing := make(chan (<-chan error), 1)
	r.running.Go(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		releasing <- r.removeServices("first")
	})
	waitFor(t, walking)
	assertRemovalAbsent(t, filepath.Join(dir, filepath.Base(sandboxlayout.ServicesSocket)))

	started := make(chan error, 1)
	heartbeat := make(chan struct{})
	r.running.Go(func() {
		r.mu.Lock()
		dir, err := r.startServices(ctx, &apiv1.Lease{Kind: apitransport.KindRole, AttemptId: "second"}, role)
		r.mu.Unlock()
		if want := r.layout.servicesDir("second"); err == nil && dir != want {
			err = fmt.Errorf("second service directory = %q, want %q", dir, want)
		}
		started <- err
		if _, err := r.request(); err != nil {
			t.Error(err)
		}
		close(heartbeat)
	})
	if err := waitFor(t, started); err != nil {
		t.Fatal(err)
	}
	waitFor(t, heartbeat)

	unblock()
	if err := waitFor(t, waitFor(t, releasing)); err != nil {
		t.Fatal(err)
	}
	assertRemovalAbsent(t, dir)
}

func checkerService(role *roles.Template) bool { return role.Role == "checker" }

func echoService(callers chan<- Caller) Service {
	return Service{
		Uses: checkerService,
		Serve: func(ctx context.Context, caller Caller, conn net.Conn) {
			defer func() { _ = conn.Close() }()
			select {
			case callers <- caller:
			case <-ctx.Done():
				return
			}
			_, _ = io.Copy(conn, conn)
		},
	}
}

func boundSocket(t *testing.T, units *processUnits, id string) string {
	t.Helper()
	argv := units.spec(unitPrefix + id).Argv
	i := slices.Index(argv, sandboxlayout.ServicesDir)
	if i < 2 || argv[i-2] != "--bind" {
		t.Fatalf("unit %s does not bind services at %s: %q", id, sandboxlayout.ServicesDir, argv)
	}
	return filepath.Join(argv[i-1], filepath.Base(sandboxlayout.ServicesSocket))
}

func dialService(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	conn, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn.(*net.UnixConn)
}

func assertServiceEcho(t *testing.T, path, payload string) {
	t.Helper()
	conn := dialService(t, path)
	// The first write includes payload so the dispatcher must preserve read-ahead.
	if _, err := fmt.Fprint(conn, "echo\n"+payload); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != payload {
		t.Fatalf("service returned %q, %v, want %q and EOF", got, err, payload)
	}
}

// The two bindings must route by listener, even when payload names the other
// attempt. Leaving a directory through acknowledgement also fails this test.
func TestAttemptServices(t *testing.T) {
	harness := buildHarness(t)
	first, releaseFirst := gateDecode(t, harness)
	second, releaseSecond := gateDecode(t, harness)
	callers := make(chan Caller, 2)
	entered, cancelled := make(chan struct{}), make(chan struct{})
	longName := strings.Repeat("x", 64)
	cfg := runnerConfig(t, &uploadClient{}, "a-token", first)
	cfg.Root = servicesRoot(t)
	cfg.Slots["agent"] = 2
	cfg.Harnesses["another"] = second
	cfg.Agent.Models["another/m"] = "model-a"
	echo := echoService(callers)
	review := echo
	review.Uses = func(role *roles.Template) bool { return role.Role == "reviewer" }
	cfg.Services = map[string]Service{
		"echo":   echo,
		longName: echo,
		"review": review,
		"waiting": {
			Uses: checkerService,
			Serve: func(ctx context.Context, _ Caller, conn net.Conn) {
				defer func() { _ = conn.Close() }()
				close(entered)
				<-ctx.Done()
				close(cancelled)
			},
		},
	}
	r := testRunner(t, cfg)
	units := r.units.(*processUnits)
	main := testRepo(t).main
	a, b := testLease("first", main), testLease("second", main)
	a.Role, b.Role = "checker", "checker"
	a.Generation, b.Generation = 2, 3
	b.WorkItem, b.Profile = "2", "another/m/default"
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{a, b}})
	t.Cleanup(func() {
		releaseFirst()
		releaseSecond()
		waitForAttempts(t, r)
	})
	waitFor(t, first.started)
	waitFor(t, second.started)

	firstPath := boundSocket(t, units, a.GetAttemptId())
	secondPath := boundSocket(t, units, b.GetAttemptId())
	for _, call := range []struct {
		path, payload string
		lease         *apiv1.Lease
	}{{firstPath, "second", a}, {secondPath, "first", b}} {
		assertServiceEcho(t, call.path, call.payload)
		want := Caller{Attempt: call.lease.GetAttemptId(), WorkItem: call.lease.GetWorkItem(), Role: call.lease.GetRole(), Generation: call.lease.GetGeneration()}
		if got := waitFor(t, callers); got != want {
			t.Errorf("service caller = %+v, want %+v", got, want)
		}
	}

	for _, name := range []string{"missing", "review", longName} {
		conn := dialService(t, firstPath)
		if _, err := fmt.Fprintln(conn, name); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("unknown service %q\n", name)
		got, err := io.ReadAll(conn)
		// Closing an overlong request can reset the connection because its
		// trailing bytes were left unread.
		closed := err == nil || name == longName && errors.Is(err, syscall.ECONNRESET)
		if !closed || string(got) != want {
			t.Errorf("service %q returned %q, %v, want %q then closure", name, got, err, want)
		}
	}

	conn := dialService(t, firstPath)
	if _, err := fmt.Fprint(conn, "waiting\n"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, entered)
	releaseFirst()
	releaseSecond()
	waitForAttempts(t, r)
	waitFor(t, cancelled)
	for _, path := range []string{firstPath, secondPath} {
		if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
			t.Errorf("services directory survived unit exit: %s (stat error %v)", filepath.Dir(path), err)
		}
	}
	if reports := requestOnce(t, r).GetAttempts(); len(reports) != 2 {
		t.Errorf("runner holds %d attempts before acknowledgement, want 2", len(reports))
	}
}

func TestAttemptWithoutServices(t *testing.T) {
	harness := buildHarness(t)
	for _, tc := range []struct {
		name, role string
		services   map[string]Service
	}{
		{"role excluded", "reviewer", map[string]Service{"echo": echoService(make(chan Caller, 1))}},
		{"no registrations", "checker", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, release := gateDecode(t, harness)
			cfg := runnerConfig(t, &uploadClient{}, "a-token", gate)
			cfg.Root, cfg.Services = servicesRoot(t), tc.services
			r := testRunner(t, cfg)
			delete(r.cfg.Services, sandboxlayout.TrackerCommand)
			lease := testLease("attempt", testRepo(t).main)
			lease.Role = tc.role
			receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
			t.Cleanup(func() {
				release()
				waitForAttempts(t, r)
			})
			waitFor(t, gate.started)
			argv := r.units.(*processUnits).spec(unitPrefix + lease.GetAttemptId()).Argv
			if slices.Contains(argv, sandboxlayout.ServicesDir) {
				t.Errorf("unit mounted services: %q", argv)
			}
			dir := r.layout.servicesDir(lease.GetAttemptId())
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("unexpected services directory %s (stat error %v)", dir, err)
			}
		})
	}
}

// Shutdown must not wait on a service handler blocked reading an idle client.
func TestRunnerStopsWithIdleServiceCall(t *testing.T) {
	_, cfg, client, _ := pausedAttempt(t, "checker")
	cfg.Root = servicesRoot(t)
	callers := make(chan Caller, 1)
	cfg.Services = map[string]Service{"echo": echoService(callers)}
	r := testRunner(t, cfg)
	units := r.units.(*processUnits)
	stop := runInBackground(t, r)
	waitUntil(t, "first event batch", func() bool { return client.events.Load() == 1 })
	id := onlyReport(t, r).GetAttemptId()
	conn := dialService(t, boundSocket(t, units, id))
	if _, err := io.WriteString(conn, "echo\n"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, callers)

	stop()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var buf [1]byte
	if _, err := conn.Read(buf[:]); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read after runner shutdown = %v, want peer closure", err)
	}
}

// Adoption must preserve the inode behind the sandbox's directory bind.
func TestAttemptServicesAfterRestart(t *testing.T) {
	_, cfg, client, _ := pausedAttempt(t, "checker")
	cfg.Root = servicesRoot(t)
	callers := make(chan Caller, 1)
	cfg.Services = map[string]Service{"echo": echoService(callers)}
	a := testRunner(t, cfg)
	units := a.units.(*processUnits)
	stop := runInBackground(t, a)
	waitUntil(t, "first event batch", func() bool { return client.events.Load() == 1 })
	report := onlyReport(t, a)
	id := report.GetAttemptId()
	path := boundSocket(t, units, id)
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	stop()
	state, err := units.state(t.Context(), unitPrefix+id)
	if err != nil || !state.Active {
		t.Fatalf("unit after runner exit = %+v, %v, want active", state, err)
	}

	// Leave the socket that an abruptly terminated runner would leave behind.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	b := testRunner(t, cfg)
	b.units = units
	runInBackground(t, b)
	waitUntil(t, "adopted services listener", func() bool {
		conn, err := net.DialTimeout("unix", path, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
	adoptedDir, err := os.Stat(filepath.Dir(path))
	if err != nil || !os.SameFile(dir, adoptedDir) {
		t.Fatalf("adoption replaced the mounted directory: %v", err)
	}
	assertServiceEcho(t, path, "adopted")
	if caller := waitFor(t, callers); caller.Attempt != id || caller.Role != "checker" || caller.Generation != report.GetGeneration() {
		t.Errorf("adopted service caller = %+v, want checker attempt %s generation %d", caller, id, report.GetGeneration())
	}
	if starts := units.startCount(unitPrefix + id); starts != 1 {
		t.Errorf("unit started %d times after adoption, want 1", starts)
	}
}
