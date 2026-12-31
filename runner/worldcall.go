package runner

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/runnerclient"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

const (
	worldArgsLimit = 1 << 20
	worldLineBytes = 4096
	journeyJudge   = "journey-judge"
)

// worldGateWait is the most an allowed call waits for other worlds' cleanup to release the world gate.
const worldGateWait = time.Minute

func usesWorld(role *roles.Template) bool {
	return role.Role == "journey-runner" || role.Role == journeyJudge
}

func usesReviewCheckout(role string) bool {
	switch role {
	case "reviewer", "risky-change-reviewer", "spike-reviewer", "checker", "rechecker", roles.ArchitectureRole:
		return true
	default:
		return false
	}
}

func servesWorld(role *roles.Template) bool {
	return usesWorld(role) || role.AllowsWorlds()
}

var (
	errNoCallerWorld        = errors.New("the attempt has no world, or its world is gone")
	errMultipleCallerWorlds = errors.New("the attempt has more than one ready world")
)

func (r *Runner) callerWorld(ctx context.Context, attempt string) (worldRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, hostManagerTimeout)
	defer cancel()
	var w worldRecord
	rows, err := r.db.QueryContext(ctx, selectWorlds+`
		WHERE released = 0 AND up_output IS NOT NULL
		AND (bound_attempt = ? OR (bound_attempt IS NULL AND worlds.attempt_id = ?))
		ORDER BY bound_attempt IS NOT NULL DESC LIMIT 2`, attempt, attempt)
	if err != nil {
		return w, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return w, err
		}
		return w, errNoCallerWorld
	}
	if err := w.scan(rows); err != nil {
		return w, err
	}
	if rows.Next() {
		var next worldRecord
		if err := next.scan(rows); err != nil {
			return worldRecord{}, err
		}
		if next.bound == w.bound {
			return worldRecord{}, errMultipleCallerWorlds
		}
	}
	return w, rows.Err()
}

func (r *Runner) prepareWorldDocs(ctx context.Context, lease *apiv1.Lease) (string, error) {
	w, err := r.callerWorld(ctx, lease.GetAttemptId())
	var up target.UpOutput
	switch {
	case errors.Is(err, errNoCallerWorld) && lease.GetRole() == journeyJudge:
	case err != nil:
		return "", err
	default:
		up, err = w.allowlist()
		if err != nil {
			return "", err
		}
	}

	dir := r.layout.docsDir(lease.GetWorkItem(), lease.GetAttemptId())
	// Replace the whole snapshot on a repeat, including files no longer selected.
	if err := r.layout.remove(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if len(up.Docs) == 0 {
		return dir, nil
	}
	head, release, err := r.layout.useTrustedMain(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	env, releaseIndex, err := r.layout.temporaryGitIndex()
	if err != nil {
		return "", err
	}
	defer releaseIndex()
	args := []string{
		"--literal-pathspecs",
		"--git-dir=" + r.layout.mirror(),
		"--work-tree=" + dir,
		"checkout",
		"--no-overlay",
		head,
		"--",
	}
	if _, err := runGitEnv(ctx, env, append(args, up.Docs...)...); err != nil {
		return "", fmt.Errorf("check out journey docs: %w", err)
	}
	return dir, nil
}

// readWorldRequest keeps the invalid request bytes for evidence, and reads
// stdin even when the arguments already require a refusal.
func readWorldRequest(conn io.Reader, call *apitransport.WorldCall) []byte {
	reader := bufio.NewReaderSize(conn, worldArgsLimit+1)
	line, err := reader.ReadSlice('\n')
	var args [][]byte
	switch {
	case errors.Is(err, bufio.ErrBufferFull):
		call.Refusal = "argument line exceeds 1 MiB"
		call.RawRequest = bytes.Clone(line[:worldArgsLimit])
		// Find the delimiter without retaining any more argument bytes.
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = reader.ReadSlice('\n')
		}
	case err != nil || json.Unmarshal(line, &args) != nil:
		call.Refusal = "expected a JSON argument line"
		call.RawRequest = bytes.Clone(line)
	default:
		for i, arg := range args {
			if call.Refusal == "" && (arg == nil || !utf8.Valid(arg) || bytes.ContainsRune(arg, 0)) {
				call.Refusal = fmt.Sprintf("invalid systemd argument %d %q", i+1, arg)
				call.RawRequest = bytes.Clone(line)
			}
			switch i {
			case 0:
				call.Position = string(arg)
			case 1:
				if call.Position == "open" || call.Position == "close" {
					call.Arguments = append(call.Arguments, string(arg))
				} else {
					call.Tool = string(arg)
				}
			default:
				call.Arguments = append(call.Arguments, string(arg))
			}
		}
		if len(args) < 2 && call.Position != "open" && call.Position != "close" && call.Refusal == "" {
			call.Refusal = "expected a position and a tool"
		}
	}
	if err != nil {
		refuseWorldCall(call, fmt.Sprintf("read argument line: %q", err))
		return nil
	}
	stdin, err := io.ReadAll(io.LimitReader(httputil.NewChunkedReader(reader), runnerclient.WorldInputLimit+1))
	switch {
	case len(stdin) > runnerclient.WorldInputLimit:
		refuseWorldCall(call, "standard input exceeds 16 MiB")
		return stdin[:runnerclient.WorldInputLimit]
	case errors.Is(err, io.ErrUnexpectedEOF):
		refuseWorldCall(call, "incomplete standard input upload")
	case err != nil:
		refuseWorldCall(call, fmt.Sprintf("read standard input: %q", err))
	}
	return stdin
}

func refuseWorldCall(c *apitransport.WorldCall, reason string) {
	if c.Refusal != "" {
		c.Refusal += ". "
	}
	c.Refusal += reason
}

// Either the caller or the resolved world marks a call as development, keeping it out of journey evidence.
func worldCallPurpose(caller Caller, w worldRecord) string {
	if caller.worlds || w.develop {
		return target.PurposeDevelop
	}
	return target.PurposeJourney
}

func (r *Runner) planWorldCall(ctx context.Context, caller Caller, call *apitransport.WorldCall) (worldRecord, []string) {
	w, err := r.callerWorld(ctx, caller.Attempt)
	if errors.Is(err, errNoCallerWorld) || errors.Is(err, errMultipleCallerWorlds) {
		refuseWorldCall(call, err.Error())
		return w, nil
	}
	if err != nil {
		call.Error = err.Error()
		return worldRecord{}, nil
	}
	call.World = w.id
	if w.holdPassed(time.Now()) {
		refuseWorldCall(call, w.holdError().Error())
		return w, nil
	}
	up, err := w.allowlist()
	if err != nil {
		call.Error = err.Error()
		return w, nil
	}
	for _, position := range up.Positions {
		if position.Name != call.Position {
			continue
		}
		call.Kind = string(position.Kind)
		if call.Refusal != "" {
			return w, nil
		}
		if strings.Contains(call.Tool, "/") || !slices.Contains(position.Tools, call.Tool) {
			refuseWorldCall(call, fmt.Sprintf("tool %q is not allowed at position %q", call.Tool, call.Position))
			return w, nil
		}
		argv := append(slices.Clone(position.Exec), call.Tool)
		return w, append(argv, call.Arguments...)
	}
	if call.Refusal == "" {
		refuseWorldCall(call, fmt.Sprintf("unknown position %q", call.Position))
	}
	return w, nil
}

func claimWorldCall(dir string, call *apitransport.WorldCall) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var latest uint64
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".json"); ok {
			if n, err := strconv.ParseUint(name, 10, 64); err == nil {
				latest = max(latest, n)
			}
		}
	}
	for n := latest + 1; n != 0; n++ {
		op := strconv.FormatUint(n, 10)
		// The start record reserves the number across concurrent calls and
		// restarts, including a crash between creation and its first write.
		file, err := os.OpenFile(filepath.Join(dir, op+".json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		call.Number = n
		return op, errors.Join(json.NewEncoder(file).Encode(call), file.Close())
	}
	return "", errors.New("world call numbers exhausted")
}

type recordedWorldCall struct {
	call apitransport.WorldCall
	data []byte
}

var errCorruptWorldCall = errors.New("corrupt world call record")

// An empty record may be left by a crash after claimWorldCall reserves its
// number. Leave the reservation in place and skip it.
func readWorldCalls(dir string) ([]recordedWorldCall, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var calls []recordedWorldCall
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		number, err := strconv.Atoi(name)
		if err != nil || number <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			continue
		}
		var call apitransport.WorldCall
		if err := json.Unmarshal(data, &call); err != nil {
			return nil, fmt.Errorf("%w: parse call %d: %v", errCorruptWorldCall, number, err)
		}
		if call.Number != uint64(number) {
			return nil, fmt.Errorf("%w: world call %d has number %d", errCorruptWorldCall, number, call.Number)
		}
		calls = append(calls, recordedWorldCall{call: call, data: data})
	}
	slices.SortFunc(calls, func(a, b recordedWorldCall) int {
		return cmp.Compare(a.call.Number, b.call.Number)
	})
	return calls, nil
}

// worldCallKinds supplies the result validator with the recorded position
// kinds, independent of anything the agent claims in its result.
func worldCallKinds(dir string) (map[int]string, error) {
	calls, err := readWorldCalls(dir)
	if err != nil {
		return nil, err
	}
	kinds := make(map[int]string)
	for _, record := range calls {
		call := record.call
		if call.Kind != "" && call.Purpose != target.PurposeDevelop {
			kinds[int(call.Number)] = call.Kind
		}
	}
	return kinds, nil
}

func (r *Runner) serveWorld(ctx context.Context, caller Caller, conn net.Conn) {
	r.serveWorldWithin(ctx, caller, conn, serviceHeaderTimeout, worldGateWait)
}

func (r *Runner) serveWorldWithin(ctx context.Context, caller Caller, conn net.Conn, uploadTimeout, gateWait time.Duration) {
	defer func() { _ = conn.Close() }()
	call := apitransport.WorldCall{Attempt: caller.Attempt, Start: time.Now().UTC(), Arguments: []string{}}
	var input []byte
	// One deadline covers the full upload, including discarding over-limit arguments.
	if err := conn.SetReadDeadline(time.Now().Add(uploadTimeout)); err != nil {
		refuseWorldCall(&call, fmt.Sprintf("set upload deadline: %q", err))
	} else {
		readDone := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
		input = readWorldRequest(conn, &call)
		readDone()
	}
	verb := caller.worlds && (call.Position == "open" || call.Position == "close")
	var w worldRecord
	var argv []string
	if verb {
		call.Tool, call.Position = call.Position, ""
	} else {
		w, argv = r.planWorldCall(ctx, caller, &call)
	}
	call.Purpose = worldCallPurpose(caller, w)
	// Replies name files under the mount made when the attempt started.
	// That directory still owns the calls after the world record goes away.
	dir := caller.worldRecords
	if dir == "" {
		dir = r.worldCallDir(w, caller.WorkItem, caller.Attempt)
	}
	op, err := claimWorldCall(dir, &call)
	if err != nil {
		_ = conn.SetWriteDeadline(time.Now().Add(serviceHeaderTimeout))
		_, _ = fmt.Fprintf(conn, "cannot record world call: %q\n", err)
		slog.Warn("claim world call", "attempt", caller.Attempt, "err", err)
		return
	}

	_ = conn.SetWriteDeadline(time.Now().Add(serviceHeaderTimeout))
	replyBy := time.Now().Add(serviceHeaderTimeout)
	var gateBy time.Time
	if verb {
		replyBy = replyBy.Add(r.developmentDeadline(caller.Attempt))
	} else if argv != nil {
		// Allow for the gate wait, shell preparation, the host unit's runtime,
		// and the supervisor's start, observation and cleanup calls.
		gateBy = time.Now().Add(gateWait)
		replyBy = gateBy.Add(serviceHeaderTimeout).Add(millis(w.commandMillis)).Add(millis(w.cleanMillis)).Add(3 * hostManagerTimeout)
	}
	_, _ = fmt.Fprintf(conn, "call %s deadline %s\n", op, replyBy.Format(time.RFC3339Nano))
	// The attempt's service context bounds the call, independent of the socket.
	var spec unitSpec
	if verb && call.Refusal == "" {
		if err := spec.writeStreams(dir, op, input); err != nil {
			call.Error = err.Error()
		} else {
			r.developmentCall(ctx, &call, spec)
		}
	} else if argv != nil {
		var state unitState
		state, spec, err = r.runWorldCommand(ctx, w.id, caller.Attempt, op, argv, input, dir, millis(w.cleanMillis), gateBy)
		call.TimedOut = state.TimedOut
		if err == nil || state.ExitStatus > 0 || state.Exited && !state.Failed {
			call.ExitStatus = &state.ExitStatus
		}
		if errors.Is(err, errWorldHoldPassed) || errors.Is(err, errNoCallerWorld) {
			refuseWorldCall(&call, err.Error())
		} else if err != nil && state == (unitState{}) {
			call.Error = err.Error()
		}
	}
	if spec.Stdin == "" {
		// Refusals and failures before unit preparation still have stream files.
		if err := spec.writeStreams(dir, op, input); err != nil {
			call.Error = err.Error()
		}
	}
	// A refused call or an unstarted unit has no stdout. Exclusive creation
	// leaves any output from the unit untouched.
	stdout, err := os.OpenFile(spec.Stdout, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		err = stdout.Close()
	}
	if err != nil && !errors.Is(err, os.ErrExist) {
		call.Error = err.Error()
	}

	end := time.Now().UTC()
	call.End = &end
	name := op + ".json"
	// The end replaces only this call's start record, even after cancellation.
	if err := publishOutputFile(dir, name, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(call)
	}); err != nil {
		call.Error = fmt.Sprintf("cannot publish world record: %v", err)
		slog.Warn("publish world call", "attempt", caller.Attempt, "call", op, "err", err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(serviceHeaderTimeout))
	_ = json.NewEncoder(conn).Encode(worldCallReply(call, spec, filepath.Join(sandboxlayout.WorldDir, name)))
}

func (r *Runner) worldCallDir(w worldRecord, item, attempt string) string {
	return r.layout.worldReportsDir(cmp.Or(w.workItem, item), cmp.Or(w.attempt, attempt))
}

func worldCallReply(c apitransport.WorldCall, spec unitSpec, path string) runnerclient.WorldReply {
	var output bytes.Buffer
	status, label := 1, "unavailable"
	if c.Refusal != "" {
		status, label = 2, "refused"
		writeWorldMessage(&output, c.Refusal)
	} else {
		// Leave room for the call number, truncation notice and status line.
		budget := logTailLines - 3
		if c.Error != "" {
			budget--
		}
		writeWorldTail(&output, spec, budget)
		if c.ExitStatus != nil {
			status, label = *c.ExitStatus, strconv.Itoa(*c.ExitStatus)
		}
		if c.TimedOut {
			label += " (timed out)"
		}
	}
	if c.Error != "" {
		writeWorldMessage(&output, fmt.Sprintf("world command failed: %q", c.Error))
	}
	_, _ = fmt.Fprintf(&output, "status %s, record %s\n", label, path)
	return runnerclient.WorldReply{Output: output.Bytes(), Status: status}
}

func writeWorldTail(output *bytes.Buffer, spec unitSpec, budget int) {
	stdout, stdoutCut := readCommandLogTail(spec.Stdout, true)
	stderr, stderrCut := readCommandLogTail(spec.Stderr, true)
	// Reserve some space for stderr, then give it whatever stdout does not use.
	stdoutRoom := min(len(stdout), budget-min(len(stderr), budget/2))
	stderrRoom := min(len(stderr), budget-stdoutRoom)
	cut := stdoutCut || stderrCut || len(stdout) > stdoutRoom || len(stderr) > stderrRoom
	for _, lines := range [][]string{stdout[len(stdout)-stdoutRoom:], stderr[len(stderr)-stderrRoom:]} {
		for _, line := range lines {
			if len(line) > worldLineBytes {
				line = line[len(line)-worldLineBytes:]
				cut = true
			}
			_, _ = fmt.Fprintln(output, line)
		}
	}
	if cut {
		_, _ = fmt.Fprintln(output, "output truncated")
	}
}

func writeWorldMessage(output *bytes.Buffer, message string) {
	const cut = "... (truncated)"
	if len(message) > worldLineBytes {
		message = message[:worldLineBytes-len(cut)] + cut
	}
	_, _ = fmt.Fprintln(output, message)
}
