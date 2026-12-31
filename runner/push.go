package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/pathname"
	"github.com/katl-dev/orchestrator/measures"
)

// Push kinds as the API names them.
const (
	pushPassing = "passing"
	pushSalvage = "salvage"
)

// Push states in runner.db.
const (
	pushIntent = "intent" // Recorded; git has not accepted it.
	pushPushed = "pushed" // GitHub accepted it; reported until acknowledged.
	pushAcked  = "acked"
)

const (
	pushTimeout = 2 * time.Minute
	// tokenRefresh is how long before its expiry the runner asks for the next token.
	tokenRefresh = 10 * time.Minute
	// tokenSlack is the time before expiry after which a token is no longer used.
	tokenSlack = 30 * time.Second
	// pushTokenEnv carries the token to the credential helper of one git process.
	pushTokenEnv = "SETER_PUSH_TOKEN"
	// pushWantedReserve is room in a request for the push_wanted flag.
	pushWantedReserve = 16
)

// pushCredentialHelper hands git the token for one push. The token travels in
// the environment of that git process only, never in an argument, in git's
// configuration or on disk.
const pushCredentialHelper = `!f() { echo username=x-access-token; echo "password=$` + pushTokenEnv + `"; }; f`

// attemptRef names the one ref an attempt pushes to. It lies outside
// refs/heads and refs/tags, so it opens no pull request.
func attemptRef(workItem, attemptID string) string {
	return "refs/katl/attempts/" + workItem + "/" + attemptID
}

// pushRow is a numbered push held in runner.db.
type pushRow struct {
	attemptID  string
	number     int64
	generation int64
	workItem   string
	commit     string
	kind       string
}

// push records that the lease's commit is to go to the attempt ref and wakes
// the pusher. It is the entry point for a round that passed its checks and
// for a salvage copy. The same commit and kind as the attempt's latest push
// adds nothing, so a repeated call is safe.
//
// The push goes to the attempt ref at once, but it is reported to the control
// plane only after every earlier push of the attempt was acknowledged, and it
// replaces the commit the branch was last confirmed moved to, or the lease's
// start head when no push moved it. Two rounds queued together therefore
// reach the control plane in order, each against the head the previous move
// left.
//
// Result delivery waits for the last passing push's acknowledgement because
// an attempt that has ended no longer admits a branch move.
func (r *Runner) push(lease *apiv1.Lease, commit, kind string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := writePush(r.db, lease, commit, kind, ""); err != nil {
		return err
	}
	r.wakePusher()
	return nil
}

func writePush(db stateWriter, lease *apiv1.Lease, commit, kind, environment string) error {
	id, item := lease.GetAttemptId(), lease.GetWorkItem()
	if !attemptIDPattern.MatchString(id) || !pathname.ValidComponent(item) || commit == "" ||
		(kind != pushPassing && kind != pushSalvage) {
		return fmt.Errorf("invalid push of %q to attempt %q of work item %q", kind, id, item)
	}

	var number int64
	var latestCommit, latestKind string
	err := db.QueryRow(`
		SELECT number, commit_hash, kind FROM pushes WHERE attempt_id = ? ORDER BY number DESC LIMIT 1
	`, id).Scan(&number, &latestCommit, &latestKind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && latestCommit == commit && latestKind == kind {
		return nil
	}
	if _, err := db.Exec(`
		INSERT INTO pushes (attempt_id, number, generation, work_item, commit_hash, start_head, kind, state)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, id, number+1, lease.GetGeneration(), item, commit, lease.GetStartHead(), kind, pushIntent); err != nil {
		return err
	}
	if kind == pushPassing && environment != "" {
		_, err := db.Exec(`
			INSERT INTO push_environments (attempt_id, number, environment) VALUES (?, ?, ?)
		`, id, number+1, environment)
		return err
	}
	return nil
}

// finishPassingPush persists the commit that may move the branch, its check
// environment (empty for a rebase pushed after its fixer failed) and its
// result together. Recovery can publish that push and replay the ended attempt.
// The caller holds mu and writePush detects a repeat of the same commit.
func (r *Runner) finishPassingPush(a *attempt, commit, environment string, result *apiv1.AttemptResult) error {
	result, valid := r.screenResult(a, result)
	if !valid {
		return r.saveEndedAttempt(a, result)
	}
	return r.finishPush(a, commit, pushPassing, environment, result)
}

// finishWorkflow preserves the unchecked tree for continuation. The caller
// holds mu. Mark the command active while releasing mu for Git and credential
// scanning, so sync can renew or stop the lease without releasing the worktree.
func (r *Runner) finishWorkflow(ctx context.Context, a *attempt, result *apiv1.AttemptResult) error {
	result, valid := r.screenResult(a, result)
	if !valid {
		return r.saveEndedAttempt(a, result)
	}
	call, cancel := context.WithTimeout(ctx, time.Duration(a.lease.GetCommandTimeoutMillis())*time.Millisecond)
	defer cancel()
	job := a.delivery
	job.step, job.cancelCommand = salvaging, cancel
	r.mu.Unlock()
	commit, err := r.workflowSalvage(call, a)
	r.mu.Lock()
	job.cancelCommand = nil
	if ctx.Err() != nil {
		return nil
	}
	if a.stopRequested {
		return r.saveEndedAttempt(a, deliveryResult(result, measures.OutcomeStopped, ""))
	}
	if err != nil {
		slog.Warn("could not salvage workflow discovery", "attempt", a.lease.GetAttemptId())
		return r.saveEndedAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	if commit == "" {
		return r.saveEndedAttempt(a, result)
	}
	return r.finishPush(a, commit, pushSalvage, "", result)
}

func (r *Runner) workflowSalvage(ctx context.Context, a *attempt) (string, error) {
	tree, err := r.worktreeTree(ctx, a.prepared.worktreeGit)
	if err != nil {
		return "", err
	}
	base, err := r.commitTree(ctx, a.lease.GetStartHead())
	if err != nil || tree == base {
		return "", err
	}
	message, err := field.NewCommitMessage("Preserve partial workflow discovery", "Continue this unchecked change after recording the operator workflow.")
	if err != nil {
		return "", err
	}
	commit, err := r.commitDelivery(ctx, a.lease, tree, message)
	if err != nil {
		return "", err
	}
	listing, err := r.scanCandidate(ctx, a, a.lease.GetStartHead(), commit)
	if err != nil {
		return "", err
	}
	if listing != "" {
		return "", errors.New("model sign-in in salvage")
	}
	return commit, nil
}

// finishPush records the push intent and ended result together. A repeat of
// the same commit and kind is detected by writePush.
func (r *Runner) finishPush(a *attempt, commit, kind, environment string, result *apiv1.AttemptResult) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := writePush(tx, a.lease, commit, kind, environment); err != nil {
		return err
	}
	updated := *a
	updated.phase, updated.result = ended, result
	if err := writeAttempt(tx, &updated); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.phase, a.result = updated.phase, updated.result
	r.cleanEndedArtifacts(a)
	r.wakePusher()
	return nil
}

func (r *Runner) wakePusher() {
	select {
	case r.pushWake <- struct{}{}:
	default:
	}
}

// pushLoop runs pushes as they are recorded and after every sync. Pushing
// stays in the runner, outside every sandbox, because it holds the token.
func (r *Runner) pushLoop(ctx context.Context) {
	r.wakePusher() // An intent can survive a restart.
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.pushWake:
		}
		if err := r.pushPending(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("push attempt refs", "error", err)
		}
	}
}

// pushPending pushes every recorded intent it can, oldest first. An intent
// that git rejects stays recorded and holds back only its own attempt's later
// intents; the next sync tries again.
func (r *Runner) pushPending(ctx context.Context) error {
	r.mu.Lock()
	rows, err := r.db.Query(`
		SELECT attempt_id, number, generation, work_item, commit_hash, kind
		FROM pushes WHERE state = ? ORDER BY attempt_id, number
	`, pushIntent)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	var intents []pushRow
	for rows.Next() {
		var row pushRow
		if err := rows.Scan(&row.attemptID, &row.number, &row.generation, &row.workItem, &row.commit, &row.kind); err != nil {
			_ = rows.Close()
			r.mu.Unlock()
			return err
		}
		intents = append(intents, row)
	}
	err = errors.Join(rows.Err(), rows.Close())
	blocked := maps.Clone(r.pushDeferred)
	r.mu.Unlock()
	if err != nil {
		return err
	}

	for _, row := range intents {
		if blocked[row.attemptID] || ctx.Err() != nil {
			continue
		}
		token, ok := r.usablePushToken()
		if !ok {
			// The next sync sees the intent and asks for a token.
			return nil
		}
		if err := r.pushOne(ctx, row, token); err != nil {
			blocked[row.attemptID] = true
			slog.Warn("push attempt ref", "attempt", row.attemptID, "push", row.number, "error", err)
		}
	}
	return nil
}

// pushCommands are the git settings of every credentialed command. The
// command talks only over the transports in protocols, with the token the
// helper supplies; the user's and the system's git configuration do not
// apply, so a URL rewrite cannot send it to an SSH remote and the machine's
// SSH identity is not used.
func (r *Runner) pushCommands(token string) (env, args []string) {
	// A non-directory HOME gives libcurl no .netrc to read.
	env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=/dev/null",
		pushTokenEnv + "=" + token,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
	}
	args = []string{"--git-dir", r.layout.mirror(), "-c", "protocol.allow=never"}
	for _, protocol := range r.pushProtocols {
		args = append(args, "-c", "protocol."+protocol+".allow=always")
	}
	return env, append(args, "-c", "credential.helper=", "-c", "credential.helper="+pushCredentialHelper)
}

// pushOne pushes one commit to its attempt ref and records that GitHub has it.
//
// Repeating it is safe: the first push creates the ref, later pushes demand
// that the ref still holds the commit this runner pushed last, and a ref that
// already holds the commit needs no push.
func (r *Runner) pushOne(ctx context.Context, row pushRow, token string) error {
	if r.cfg.Remote == "" {
		return errors.New("runner has no remote to push to")
	}
	ref := attemptRef(row.workItem, row.attemptID)
	ctx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()
	if _, err := runGit(ctx, "check-ref-format", ref); err != nil {
		return err
	}
	// A commit the mirror lacks fails for every token alike.
	if _, err := runGit(ctx, "--git-dir", r.layout.mirror(), "cat-file", "-e", row.commit+"^{commit}"); err != nil {
		return err
	}

	var expect string
	err := r.db.QueryRow(`
		SELECT commit_hash FROM pushes WHERE attempt_id = ? AND number < ? AND state <> ?
		ORDER BY number DESC LIMIT 1
	`, row.attemptID, row.number, pushIntent).Scan(&expect)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	env, credentials := r.pushCommands(token)
	// An empty expectation makes the first push fail if the ref exists. The
	// refspec is explicit and tags are never added to it.
	_, pushErr := runGitEnv(ctx, env, append(credentials, "push", "--porcelain", "--no-follow-tags",
		"--force-with-lease="+ref+":"+expect, r.cfg.Remote, row.commit+":"+ref)...)
	if pushErr != nil {
		// The error text decides nothing. Only the ref's value does.
		listing, readErr := runGitEnv(ctx, env, append(credentials, "ls-remote", r.cfg.Remote, ref)...)
		held := remoteRefValue(listing, ref)
		switch {
		case readErr == nil && held == row.commit:
			// An earlier push or a lost answer: the ref has the commit.
		case readErr == nil && held != expect:
			// The ref holds something this runner did not push. The push
			// waits, and the next sync tries again. Other attempts push on.
			return fmt.Errorf("ref %s holds %q, not the %q this runner pushed last: %w", ref, held, expect, pushErr)
		default:
			// The ref is as expected or unreadable, so the credential is the
			// likeliest refusal, such as an expired token. Ask for the next.
			r.deferRefusedPush(row.attemptID)
			return errors.Join(pushErr, readErr)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	_, err = r.db.Exec(`UPDATE pushes SET state = ? WHERE attempt_id = ? AND number = ? AND state = ?`,
		pushPushed, row.attemptID, row.number, pushIntent)
	return err
}

// remoteRefValue reads the value of ref from ls-remote output, or "" when
// the remote lacks it.
func remoteRefValue(listing, ref string) string {
	for line := range strings.SplitSeq(listing, "\n") {
		if value, name, ok := strings.Cut(line, "\t"); ok && name == ref {
			return value
		}
	}
	return ""
}

// usablePushToken returns the held token while it can still authorise a push.
func (r *Runner) usablePushToken() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pushToken == "" || !time.Now().Before(r.pushTokenExpires.Add(-tokenSlack)) {
		return "", false
	}
	return r.pushToken, true
}

// deferRefusedPush holds this attempt until the next sync answer and asks for
// a fresh token. Other attempts can still use the held token.
func (r *Runner) deferRefusedPush(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pushTokenStale = true
	r.pushDeferred[id] = true
}

// pushWanted runs with mu held. It asks the control plane for a token while a
// push waits for one that is missing, refused or about to run out.
func (r *Runner) pushWanted() (bool, error) {
	var waiting bool
	if err := r.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pushes WHERE state = ?)`, pushIntent).Scan(&waiting); err != nil || !waiting {
		return false, err
	}
	return r.pushToken == "" || r.pushTokenStale || time.Now().After(r.pushTokenExpires.Add(-tokenRefresh)), nil
}

// pushReports runs with mu held. A push GitHub accepted is reported until the
// control plane acknowledges it, once every earlier push of its attempt has
// been acknowledged. It replaces the commit the latest acknowledged move put
// the branch at, or the lease's start head when none did.
func (r *Runner) pushReports() ([]*apiv1.PushReport, error) {
	rows, err := r.db.Query(`
		SELECT p.attempt_id, p.number, p.generation, p.commit_hash, p.kind, COALESCE((
			SELECT m.commit_hash FROM pushes m
			WHERE m.attempt_id = p.attempt_id AND m.number < p.number AND m.kind = ? AND m.state = ? AND m.moved = 1
			ORDER BY m.number DESC LIMIT 1), p.start_head), COALESCE(e.environment, '')
		FROM pushes p
		LEFT JOIN push_environments e ON e.attempt_id = p.attempt_id AND e.number = p.number
		WHERE p.state = ? AND NOT EXISTS (
			SELECT 1 FROM pushes q WHERE q.attempt_id = p.attempt_id AND q.number < p.number AND q.state <> ?)
		ORDER BY p.attempt_id, p.number
	`, pushPassing, pushAcked, pushPushed, pushAcked)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var reports []*apiv1.PushReport
	for rows.Next() {
		report := &apiv1.PushReport{}
		if err := rows.Scan(&report.AttemptId, &report.Number, &report.Generation, &report.Commit, &report.Kind, &report.Replaces, &report.Environment); err != nil {
			return nil, err
		}
		reports = append(reports, report)
	}
	return reports, rows.Err()
}

// receivePushes runs with mu held. Repeating an acknowledgement changes no row.
func (r *Runner) receivePushes(response *apiv1.SyncResponse) error {
	for _, ack := range response.GetPushesAcknowledged() {
		if _, err := r.db.Exec(`UPDATE pushes SET state = ?, moved = ? WHERE attempt_id = ? AND number = ? AND state <> ?`,
			pushAcked, ack.GetMoved(), ack.GetAttemptId(), ack.GetNumber(), pushAcked); err != nil {
			return err
		}
	}
	if token := response.GetPushToken(); token.GetToken() != "" {
		r.pushToken, r.pushTokenStale = token.GetToken(), false
		r.pushTokenExpires = time.Now().Add(time.Duration(token.GetTimeLeftMillis()) * time.Millisecond)
	}
	clear(r.pushDeferred)
	r.wakePusher()
	return nil
}

// addPushes runs with mu held. Push reports and acknowledgements keep leases
// alive, so they are sized before the plan readings and results, which share
// what remains. A report that does not fit stays recorded and rides in a
// later request. A read failure leaves the pushes out of this request.
func (r *Runner) addPushes(req *apiv1.SyncRequest) {
	reports, err := r.pushReports()
	if err == nil {
		req.PushWanted, err = r.pushWanted()
	}
	if err != nil {
		slog.Warn("read pushes", "error", err)
		return
	}
	remaining := apitransport.MaxMessageSize - proto.Size(req) - pushWantedReserve
	for _, report := range reports {
		size := proto.Size(&apiv1.SyncRequest{Pushes: []*apiv1.PushReport{report}})
		if size > remaining {
			break
		}
		remaining -= size
		req.Pushes = append(req.Pushes, report)
	}
}
