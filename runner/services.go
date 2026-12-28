package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const (
	serviceHeaderLimit   = 64
	serviceHeaderTimeout = 10 * time.Second
)

// Service selects the roles it serves. Serve owns conn and closes it when done.
// When the attempt's listener closes, the context is cancelled and the runner
// expires the connection's read deadline. The connection remains open for
// replies. A handler that resets the read deadline after cancellation must
// unblock its own reads.
type Service struct {
	Uses  func(*roles.Template) bool
	Serve func(ctx context.Context, caller Caller, conn net.Conn)
}

// Caller identifies the attempt whose socket accepted a service call.
type Caller struct {
	Attempt, WorkItem, Role string
	Generation              int64
	worldRecords            string
	worlds                  bool
}

// startServices returns the directory to bind, or an empty path if the role
// uses no registered service. The lease identity was validated during prepare.
func (r *Runner) startServices(ctx context.Context, lease *apiv1.Lease, role *roles.Template) (string, error) {
	services := make(map[string]Service)
	for name, svc := range r.cfg.Services {
		if svc.Uses(role) {
			services[name] = svc
		}
	}
	if len(services) == 0 {
		return "", nil
	}

	id := lease.GetAttemptId()
	caller := Caller{Attempt: id, WorkItem: lease.GetWorkItem(), Role: lease.GetRole(), Generation: lease.GetGeneration()}
	if role.AllowsWorlds() {
		caller.worlds = true
		caller.worldRecords = r.layout.worldReportsDir(caller.WorkItem, id)
	} else if usesWorld(role) {
		records, err := r.loadWorldRecords(ctx, id)
		if err != nil {
			return "", fmt.Errorf("load world records mount: %w", err)
		}
		caller.worldRecords = records
	}
	dir := r.layout.servicesDir(id)
	path := filepath.Join(dir, filepath.Base(sandboxlayout.ServicesSocket))
	r.servicesMu.Lock()
	defer r.servicesMu.Unlock()
	if r.serviceStops[id] != nil {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// A restart replaces a stale socket at the same path in the bound directory.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// The sandbox dials through a short mount path. Bind through the open
	// directory so a long runner root also fits Linux's sockaddr_un.
	socketDir, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	address := filepath.Join("/proc/self/fd", strconv.FormatUint(uint64(socketDir.Fd()), 10), filepath.Base(path))
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		_ = socketDir.Close()
		return "", err
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := sync.OnceFunc(func() {
		cancel()
		_ = listener.Close()
		_ = socketDir.Close()
	})
	r.serviceStops[id] = stop
	r.running.Go(func() {
		onCancel := context.AfterFunc(ctx, stop)
		defer onCancel()
		var calls sync.WaitGroup
		defer calls.Wait()
		// Let accepted calls record their results before the runner closes its state.
		defer stop()
		for {
			conn, err := listener.Accept()
			if err != nil {
				if ctx.Err() == nil {
					slog.Warn("accept attempt service", "attempt", id, "err", err)
				}
				return
			}
			calls.Go(func() { serveCall(ctx, caller, services, conn) })
		}
	})
	return dir, nil
}

// removeServices stops the listener before releasing its directory. The
// filesystem work runs in the background because callers may hold mu.
// A nil channel means the ID could not name a service directory.
func (r *Runner) removeServices(id string) <-chan error {
	// Persisted waiting or failed leases may have never passed preparation.
	if !attemptIDPattern.MatchString(id) {
		return nil
	}
	r.servicesMu.Lock()
	if stop := r.serviceStops[id]; stop != nil {
		stop()
		delete(r.serviceStops, id)
	}
	r.servicesMu.Unlock()

	done := make(chan error, 1)
	dir := r.layout.servicesDir(id)
	r.running.Go(func() {
		err := r.layout.remove(dir)
		if err != nil {
			slog.Warn("remove attempt services", "path", dir, "error", err)
		}
		done <- err
		close(done)
	})
	return done
}

// serviceConn keeps any payload bytes buffered while reading the service name.
type serviceConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c serviceConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func serveCall(ctx context.Context, caller Caller, services map[string]Service, conn net.Conn) {
	if err := conn.SetReadDeadline(time.Now().Add(serviceHeaderTimeout)); err != nil {
		_ = conn.Close()
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()
	reader := bufio.NewReaderSize(conn, serviceHeaderLimit)
	header, err := reader.ReadSlice('\n')
	name := strings.TrimSuffix(string(header), "\n")
	service, ok := services[name]
	if err != nil || name == "" || !ok {
		if conn.SetWriteDeadline(time.Now().Add(serviceHeaderTimeout)) == nil {
			_, _ = fmt.Fprintf(conn, "unknown service %q\n", name)
		}
		_ = conn.Close()
		return
	}
	// Check cancellation after clearing the header deadline so a concurrent
	// cancellation either prevents dispatch or interrupts the handler's reads.
	if err := conn.SetReadDeadline(time.Time{}); err != nil || ctx.Err() != nil {
		_ = conn.Close()
		return
	}
	service.Serve(ctx, caller, serviceConn{Conn: conn, reader: reader})
}
