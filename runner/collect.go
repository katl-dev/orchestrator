package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

// readTurnEnded runs with mu held, including when an adopted unit exits.
func (r *Runner) readTurnEnded(a *attempt, result *apiv1.AttemptResult, session *agent.Session, usage *agent.UsageReport, cause apitransport.TerminalCause) error {
	if job := a.delivery; job != nil {
		result.UsageFinal = job.usageFinal && result.UsageFinal
	} else if a.turn != nil && a.turn.eventsBase > 0 {
		// Adoption knows the earlier usage totals but not their finality.
		result.UsageFinal = false
	}
	if cause != "" {
		return r.endWithCause(a, result, cause)
	}
	if result.GetOutcome() != string(measures.OutcomeDone) {
		return r.endAttempt(a, result)
	}
	id := a.lease.GetAttemptId()
	template, err := roles.Load(a.lease.GetRole())
	if err != nil {
		slog.Warn("could not load the result template", "attempt", id)
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	resultContext, err := r.attemptResultContext(a)
	if err != nil {
		slog.Warn("invalid lease result context", "attempt", id, "error", err)
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	if err := template.Validate(result.GetBody(), resultContext); err != nil {
		slog.Warn("invalid read-only result", "attempt", id)
		var invalid *roles.Invalid
		if errors.As(err, &invalid) {
			// Screen the body before its validation problems can reach a repair brief.
			result, valid := r.screenResult(a, result)
			if !valid {
				return r.refuseWithheldResult(a, result)
			}
			return r.repairOrFailRead(a, result, session, usage, invalid)
		}
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	result, files, invalid := r.screenResultFiles(a, template, result)
	if invalid != nil {
		return r.repairOrFailRead(a, result, session, usage, invalid)
	}
	if result.GetOutcome() != string(measures.OutcomeDone) {
		return r.saveEndedAttempt(a, result)
	}
	var worker struct {
		Status string
		Need   struct{ Kind string }
	}
	if err := json.Unmarshal(result.GetBody(), &worker); err != nil {
		slog.Warn("invalid read-only result status or need", "attempt", id)
		return r.saveEndedAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	if len(files) != 0 {
		// A crash before saving the ended attempt decodes and collects again.
		// The attempt and round key keeps one copy.
		if err := r.recordRoundFilesLocked(id, 1, files); err != nil {
			return err
		}
	}
	if worker.Status == "stopped" {
		result = deliveryResult(result, measures.OutcomeStopped, worker.Need.Kind)
	}
	return r.saveEndedAttempt(a, result)
}

func (r *Runner) attemptResultContext(a *attempt) (roles.Context, error) {
	resultContext, err := decodeResultContext(a.lease.GetResultContext())
	if err != nil {
		return roles.Context{}, err
	}
	resultContext.HeadLine = checkoutHeadLine(r.layout.leaseCheckout(a.lease))
	if a.lease.GetRole() == "journey-runner" {
		resultContext.CallKinds, err = worldCallKinds(r.layout.worldReportsDir(a.lease.GetWorkItem(), a.lease.GetAttemptId()))
		if err != nil {
			return roles.Context{}, fmt.Errorf("read world call kinds: %w", err)
		}
	}
	return resultContext, nil
}

// Deliberate duplication: agent/standalone/attempt.go's openHeadLine
// reads lines with the same semantics, refusing non-regular files. Join these
// when standalone and the runner share an attempt context.
func checkoutHeadLine(dir string) func(string, int) (string, bool) {
	files := make(map[string][]string)
	return func(path string, n int) (string, bool) {
		lines, cached := files[path]
		if !cached {
			// Cache unreadable paths as having no lines, too.
			files[path] = nil
			root, err := os.OpenRoot(dir)
			if err != nil {
				return "", false
			}
			defer func() { _ = root.Close() }()
			// Open through the root to confine the path, which openRegularFile cannot do.
			file, err := root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
			if err != nil {
				return "", false
			}
			defer func() { _ = file.Close() }()
			if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
				return "", false
			}
			content, err := io.ReadAll(file)
			if err != nil {
				return "", false
			}
			for line := range strings.SplitAfterSeq(string(content), "\n") {
				if line != "" {
					lines = append(lines, strings.TrimSuffix(line, "\n"))
				}
			}
			files[path] = lines
		}
		if n < 1 || n > len(lines) {
			return "", false
		}
		return lines[n-1], true
	}
}

func (r *Runner) repairOrFailRead(a *attempt, result *apiv1.AttemptResult, session *agent.Session, usage *agent.UsageReport, invalid *roles.Invalid) error {
	role := a.lease.GetRole()
	if a.delivery != nil || a.turn != nil || (session == nil && !freshReadRepair(role) && role != roles.ArchitectureRole) {
		return r.refuseResult(a, result, invalid)
	}
	brief := invalid.RepairBrief()
	snapshot := encodeUsage(usage, result.GetUsageSequence())
	if a.prepared == nil {
		// Adoption has the answer but must rebuild the environment outside mu.
		updated := *a
		updated.phase, updated.usageLatest = waiting, snapshot
		updated.readRepair = &parkedRepair{brief: brief, session: session, result: result}
		if err := r.parkReadRepair(&updated); err != nil {
			return err
		}
		a.phase, a.usageLatest, a.readRepair = updated.phase, updated.usageLatest, updated.readRepair
	} else {
		if cause, err := r.prepareReadRepairTurn(a, result, session, brief); err != nil {
			return r.failReadRepair(a, result, cause, err)
		}
		a.usageLatest = snapshot
		if err := r.saveAttempt(a); err != nil {
			return err
		}
	}
	r.enqueue(a)
	return nil
}

// Triager, Diagnoser and Decision are asks, so even their repair turns start fresh.
func freshReadRepair(role string) bool {
	return role == "triager" || role == "diagnoser" || role == roles.DecisionRole
}

func (r *Runner) prepareReadRepair(p *prepared, repairBrief string, session *agent.Session) (apitransport.TerminalCause, error) {
	if session == nil || freshReadRepair(p.role.Role) || !p.harness.Capabilities().Resume {
		return r.prepareLaunch(p, p.brief+"\n\n"+repairBrief, nil)
	}
	return r.prepareLaunch(p, repairBrief, session)
}

func (r *Runner) prepareReadRepairTurn(a *attempt, result *apiv1.AttemptResult, session *agent.Session, repairBrief string) (apitransport.TerminalCause, error) {
	if cause, err := r.prepareReadRepair(a.prepared, repairBrief, session); err != nil {
		return cause, err
	}
	a.delivery = &deliveryJob{round: 2, step: nextTurn, session: session, result: result, usageFinal: result.UsageFinal}
	return "", nil
}

func (r *Runner) failReadRepair(a *attempt, result *apiv1.AttemptResult, cause apitransport.TerminalCause, err error) error {
	slog.Warn("prepare read-only repair turn", "attempt", a.lease.GetAttemptId(), "error", err)
	return r.endWithCause(a, deliveryResult(result, measures.OutcomeFailed, ""), cause)
}

func decodeResultContext(message *apiv1.ResultContext) (roles.Context, error) {
	if message == nil {
		return roles.Context{}, nil
	}
	earlier := message.GetEarlierFindings()
	if earlier < 0 || earlier > math.MaxInt {
		return roles.Context{}, errors.New("earlier_findings must be a nonnegative int")
	}
	if earlier > 0 && !message.GetLaterRound() {
		return roles.Context{}, errors.New("earlier_findings must be zero in the first round")
	}
	capacity := message.GetReleaseCapacity()
	if capacity < 0 || capacity > math.MaxInt {
		return roles.Context{}, errors.New("release_capacity must be a nonnegative int")
	}
	spikeDependants, err := decodeIssueNumbers("spike_dependants", message.GetSpikeDependants())
	if err != nil {
		return roles.Context{}, err
	}
	releaseCandidates, err := decodeIssueNumbers("release_candidates", message.GetReleaseCandidates())
	if err != nil {
		return roles.Context{}, err
	}
	resultContext := roles.Context{
		RequestKind:       message.GetRequestKind(),
		MarkConfigured:    message.GetMarkConfigured(),
		Marked:            message.GetMarked(),
		HasWorkflow:       message.GetHasWorkflow(),
		LaterRound:        message.GetLaterRound(),
		EarlierFindings:   int(earlier),
		Elsewhere:         make([][]field.Location, len(message.GetElsewhere())),
		OpenIssues:        make([][]int, len(message.GetElsewhere())),
		FollowUpKeys:      message.GetFollowUpKeys(),
		SpikeDependants:   spikeDependants,
		SpikeFiledByLoop:  message.GetSpikeFiledByLoop(),
		RequiredSection:   message.GetRequiredSection(),
		ReleaseCandidates: releaseCandidates,
		ReleaseCapacity:   int(capacity),
		Refusal:           message.GetRefusal(),
	}
	// The checker only compares sites for equality, so it needs no head line counts.
	anyFile := func(string) (int, bool) { return math.MaxInt, true }
	for i, finding := range message.GetElsewhere() {
		for j, number := range finding.GetOpenIssues() {
			if number <= 0 || number > math.MaxInt {
				return roles.Context{}, fmt.Errorf("elsewhere[%d].open_issues[%d] is not an issue number", i, j)
			}
			resultContext.OpenIssues[i] = append(resultContext.OpenIssues[i], int(number))
		}
		for j, site := range finding.GetSites() {
			line := site.GetLine()
			if line < math.MinInt || line > math.MaxInt {
				return roles.Context{}, fmt.Errorf("elsewhere[%d].sites[%d].line is out of range", i, j)
			}
			location, err := field.NewLocation(site.GetPath(), int(line), anyFile)
			if err != nil {
				// NewLocation's error can contain a path supplied by the model.
				return roles.Context{}, fmt.Errorf("elsewhere[%d].sites[%d] is not a valid location", i, j)
			}
			resultContext.Elsewhere[i] = append(resultContext.Elsewhere[i], location)
		}
	}
	for i, key := range resultContext.FollowUpKeys {
		if key == "" {
			return roles.Context{}, fmt.Errorf("follow_up_keys[%d] is empty", i)
		}
	}
	if architecture := message.GetArchitecture(); architecture != nil {
		context := &roles.ArchitectureContext{Window: architecture.GetWindow(), Duplicates: architecture.GetDuplicates()}
		for i, candidate := range architecture.GetCandidates() {
			evidence := roles.SpreadEvidence{
				ID:      candidate.GetId(),
				Measure: roles.SpreadMeasure(candidate.GetMeasure()),
				Sites:   candidate.GetSites(),
			}
			if sites := candidate.GetWindowSites(); len(sites) != 0 {
				evidence.WindowSites = make(map[string]roles.SpreadEvidenceSite, len(sites))
				for id, site := range sites {
					evidence.WindowSites[id] = roles.SpreadEvidenceSite{
						Commit: site.GetCommit(),
						Path:   site.GetPath(),
						File:   site.GetFile(),
						Side:   site.GetSide(),
					}
				}
			}
			if matches := candidate.GetMatches(); len(matches) != 0 {
				evidence.Matches = make(map[int]bool, len(matches))
				for _, number := range matches {
					if number <= 0 || number > math.MaxInt {
						return roles.Context{}, fmt.Errorf("architecture.candidates[%d] has an invalid match", i)
					}
					evidence.Matches[int(number)] = true
				}
			}
			context.Candidates = append(context.Candidates, evidence)
		}
		if err := context.Validate(); err != nil {
			return roles.Context{}, err
		}
		resultContext.Architecture = context
	}
	return resultContext, nil
}

func decodeIssueNumbers(fieldName string, numbers []int64) ([]int, error) {
	var decoded []int
	for i, number := range numbers {
		if number <= 0 || number > math.MaxInt {
			return nil, fmt.Errorf("%s[%d] is not an issue number", fieldName, i)
		}
		decoded = append(decoded, int(number))
	}
	return decoded, nil
}

// screenResultFiles screens a validated document before collecting its files.
// A validation problem is eligible for repair. An unreadable file uses the
// attempt's normal end outcome, which is stopped for an adopted delivery.
// A credential match or a failed credential scan returns a failed result.
func (r *Runner) screenResultFiles(a *attempt, template *roles.Template, result *apiv1.AttemptResult) (*apiv1.AttemptResult, map[string][]byte, *roles.Invalid) {
	result, valid := r.screenResult(a, result)
	if !valid {
		return result, nil, nil
	}
	files, err := r.collectFiles(a, template, result.GetBody())
	if err != nil {
		var invalid *roles.Invalid
		if errors.As(err, &invalid) {
			return result, nil, invalid
		}
		result = deliveryResult(result, measures.OutcomeFailed, "")
		if errors.Is(err, errResultFileRead) {
			result, _ = r.screenEndedResult(a, result)
		}
		return result, nil, nil
	}
	return result, files, nil
}

// collectFiles reads and screens a validated result's files with mu held.
// The caller decides when and under which round to record them.
func (r *Runner) collectFiles(a *attempt, template *roles.Template, body []byte) (map[string][]byte, error) {
	entries := template.Files()
	if len(entries) == 0 {
		return nil, nil
	}
	id := a.lease.GetAttemptId()
	out := r.layout.outDir(a.lease.GetWorkItem(), id)
	files := make(map[string][]byte, len(entries))
	var invalid roles.Invalid
	refused := make(map[string]bool)
	for _, entry := range entries {
		data, err := readResultFile(filepath.Join(out, entry.File), entry.Cap())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if errors.Is(err, unix.ELOOP) || errors.Is(err, errNotRegular) {
			refused[entry.File] = true
			invalid.Problems = append(invalid.Problems, roles.Problem{Path: entry.File, Message: "must be a regular file, not a link or special file"})
			continue
		}
		if err != nil {
			slog.Warn("could not read a regular result file", "attempt", id, "file", entry.File)
			return nil, fmt.Errorf("%w: %w", errResultFileRead, err)
		}
		files[entry.File] = data
	}
	// Screen every readable file before offering repair, even if validation
	// would also fail. Sign-in failures must never be repairable.
	if len(files) != 0 {
		patterns, err := a.signIn.patterns()
		if err != nil {
			slog.Warn("could not scan result files for model sign-in", "attempt", id, "files", slices.Sorted(maps.Keys(files)))
			return nil, err
		}
		matched := false
		for _, entry := range entries {
			matches := scanText(patterns, files[entry.File])
			r.recordSignInMatches(a, credentialResult, entry.File, matches)
			matched = matched || len(matches) != 0
		}
		if matched {
			return nil, errors.New("model sign-in in result files")
		}
	}
	if err := template.ValidateFiles(body, files); err != nil {
		var validation *roles.Invalid
		if !errors.As(err, &validation) {
			return nil, err
		}
		for _, problem := range validation.Problems {
			// A refused open already explains why this file could not be read.
			if !refused[problem.Path] {
				invalid.Problems = append(invalid.Problems, problem)
			}
		}
	}
	if len(invalid.Problems) != 0 {
		for _, problem := range invalid.Problems {
			slog.Warn("invalid result file presence or content", "attempt", id, "file", problem.Path)
		}
		return nil, &invalid
	}
	if len(files) == 0 {
		return nil, nil
	}
	return files, nil
}

func readResultFile(path string, maxChars int) ([]byte, error) {
	file, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	// One extra byte makes a file over the byte limit fail validation
	// instead of accepting a prefix. The cap itself counts characters.
	return io.ReadAll(io.LimitReader(file, int64(utf8.UTFMax*maxChars)+1))
}

var (
	errNotRegular     = errors.New("not a regular file")
	errResultFileRead = errors.New("could not read a result file")
)

func readRegularFileLimit(path string, limit int) ([]byte, error) {
	file, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return data, nil
}

// openRegularFile rejects special files left by a command without waiting
// for another process to open a pipe.
func openRegularFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("%q is %w", path, errNotRegular)
	}
	return file, nil
}
