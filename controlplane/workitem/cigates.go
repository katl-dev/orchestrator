package workitem

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

type headChecks struct {
	PR                     int            `json:"pr,omitempty"`
	Head                   string         `json:"head"`
	FirstObservedAt        time.Time      `json:"first_observed_at,omitzero"`
	PreviousHeadObservedAt time.Time      `json:"previous_head_observed_at,omitzero"`
	PushedAt               time.Time      `json:"pushed_at,omitzero"`
	Gates                  []ciGateResult `json:"gates,omitempty"`
	evidencePublication
}

type ciResult string

const (
	ciPass  ciResult = "pass"
	ciFail  ciResult = "fail"
	ciWait  ciResult = "wait"
	ciError ciResult = "error"
)

type ciGateResult struct {
	Attempt    string   `json:"attempt,omitempty"`
	Gate       string   `json:"gate"`
	Check      string   `json:"check,omitempty"`
	RunID      int64    `json:"run_id,omitempty"`
	URL        string   `json:"url,omitempty"`
	Conclusion string   `json:"conclusion,omitempty"`
	Result     ciResult `json:"result"`
	Problem    string   `json:"problem,omitempty"`
}

func (item *itemRecord) observeCheckHead(pr *PRFact, now time.Time) bool {
	if pr == nil || pr.Closed || pr.Merged {
		return false
	}
	var previous time.Time
	if checks := item.Checks; checks != nil {
		if checks.Head == pr.Head && checks.PR == pr.Number && !checks.FirstObservedAt.IsZero() {
			return false
		}
		// Keep the final evidence and publication intent of a superseded head
		// so its publication can finish even if that head never returns.
		if !checks.Evidence.IntentAt.IsZero() {
			if item.PreviousEvidence == nil {
				item.PreviousEvidence = make(map[string]previousEvidence)
			}
			item.PreviousEvidence[evidenceKey(*checks)] = previousEvidence{
				evidencePublication: checks.evidencePublication,
				PR:                  checks.PR,
				Body:                renderEvidence(*checks),
			}
		}
		previous = checks.FirstObservedAt
	}
	if item.Checks == nil || item.Checks.Head != pr.Head || item.Checks.FirstObservedAt.IsZero() {
		item.Checks = &headChecks{
			Head: pr.Head, FirstObservedAt: now.UTC(), PreviousHeadObservedAt: previous,
		}
	}
	// The publication key includes the PR, but the head's clock does not.
	item.Checks.PR = pr.Number
	key := evidenceKey(*item.Checks)
	item.Checks.evidencePublication = item.PreviousEvidence[key].evidencePublication
	delete(item.PreviousEvidence, key)
	return true
}

const evidenceKind = "evidence"

func evidenceKey(checks headChecks) string {
	return fmt.Sprintf("%d/%s", checks.PR, checks.Head)
}

func renderEvidence(checks headChecks) string {
	var body strings.Builder
	fmt.Fprintf(&body, "**CI gate evidence for head %s**\n\n", field.CodeSpan(checks.Head))
	for _, gate := range checks.Gates {
		if gate.Check == "" {
			continue
		}
		fmt.Fprintf(&body, "- %s (%s): %s", field.CodeSpan(gate.Gate), field.CodeSpan(gate.Check), gate.Result)
		if gate.Conclusion != "" {
			fmt.Fprintf(&body, " (%s)", field.CodeSpan(gate.Conclusion))
		}
		if gate.Problem != "" {
			fmt.Fprintf(&body, " — %s", gate.Problem)
		}
		if gate.URL != "" {
			fmt.Fprintf(&body, " — [check run](%s)", gate.URL)
		}
		body.WriteByte('\n')
	}
	body.WriteString("\n" + issues.Marker(issues.ToolPrefix, evidenceKind, evidenceKey(checks)))
	return body.String()
}

type checkObservation struct {
	runs        []github.MergeCheckRun
	runnerGates []string
	gateResults []controlplane.RecordedGateResult
	changed     github.ChangedPaths
}

func (r reconciler) observeChecks(ctx context.Context, key controlplane.Key, cfg target.Config, branch string, checks *headChecks, f *Facts) (*checkObservation, error) {
	_, rule := Compute(*f)
	if rule < fixRule || rule > fixRule+2 || f.PR == nil {
		return nil, nil
	}
	var observed checkObservation
	var results []ciGateResult
	var readPaths, readAdmission, admitted, readPush bool
	for _, name := range slices.Sorted(maps.Keys(cfg.Gates)) {
		gate := cfg.Gates[name]
		check, matches := gate.Check(f.PR.Base)
		runnerGate := len(gate.Command) != 0
		if !matches && !runnerGate {
			continue
		}
		if runnerGate && r.material != nil {
			if !readAdmission {
				var err error
				admitted, err = r.material.HeadAdmitted(ctx, key, branch, f.PR.Head)
				if err != nil {
					return nil, err
				}
				readAdmission = true
			}
			// A head that cannot run gates waits without a path read.
			if !admitted {
				results = append(results, ciGateResult{Gate: name, Result: ciWait})
				continue
			}
		}
		if gate.Paths != nil {
			if !readPaths {
				diff, err := r.repo.ChangedPaths(ctx, f.PR.comparisonBase(), f.PR.Head)
				if err != nil {
					return nil, fmt.Errorf("resolve gates for pull request #%d: %w", f.PR.Number, err)
				}
				observed.changed, readPaths = diff, true
			}
			if !diffMatches(gate.Paths, observed.changed) {
				continue
			}
		}
		if runnerGate {
			if len(observed.runnerGates) == 0 {
				var err error
				observed.gateResults, err = r.store.GateResults(ctx, key.ID)
				if err != nil {
					return nil, err
				}
			}
			observed.runnerGates = append(observed.runnerGates, name)
			check, err := r.loadGateCheck(ctx, key, f.PR.Head, name)
			if err != nil {
				return nil, err
			}
			result := ciGateResult{Gate: name, Result: ciWait}
			if evidence, ok := gateResultOnHead(observed.gateResults, check, *f.PR, name, gate); ok {
				result.Result = runnerGateResult(evidence.GateResult)
				if result.Result != ciPass {
					result.Attempt = evidence.AttemptID
				}
				f.GateErrorRepeated = f.GateErrorRepeated || result.Result == ciError &&
					gateErrorRepeated(evidence, observed.gateResults, f.Attempts)
			}
			results = append(results, result)
			continue
		}
		if observed.runs == nil {
			var err error
			observed.runs, err = r.repo.MergeCheckRuns(ctx, f.PR.Head)
			if err != nil {
				return nil, fmt.Errorf("read check runs for pull request #%d: %w", f.PR.Number, err)
			}
			// An empty listing also answers all the remaining gates.
			if observed.runs == nil {
				observed.runs = []github.MergeCheckRun{}
			}
		}
		var latest github.MergeCheckRun
		for _, run := range observed.runs {
			if run.AppSlug == gate.App && run.Name == check && run.ID > latest.ID {
				latest = run
			}
		}
		result := ciGateResult{
			Gate: name, Check: check, RunID: latest.ID, URL: latest.URL,
			Conclusion: latest.Conclusion, Result: checkResult(latest.Conclusion),
		}
		switch result.Result {
		case ciError:
			result.Problem = "Check concluded action_required."
		case ciWait:
			if checks.PushedAt.IsZero() && !readPush && r.now().Before(checks.FirstObservedAt.Add(gate.Timeout.Duration)) {
				readPush = true
				pushedAt, err := r.headPushedAt(ctx, branch, checks)
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				// Activity is optional evidence. Keep the observation clock
				// running through missing entries and failed reads.
				if err == nil {
					checks.PushedAt = pushedAt
				}
			}
			start, event := checks.PushedAt, "the head's push"
			if start.IsZero() {
				start, event = checks.FirstObservedAt, "first observing this head"
			}
			if !r.now().Before(start.Add(gate.Timeout.Duration)) {
				result.Result = ciError
				result.Problem = fmt.Sprintf("No concluded check within %s of %s.", gate.Timeout.Duration, event)
			}
		}
		results = append(results, result)
	}
	checks.Gates = results
	applyCheckFacts(f, results)
	return &observed, nil
}

func (r reconciler) headPushedAt(ctx context.Context, branch string, checks *headChecks) (time.Time, error) {
	activity, err := r.repo.BranchActivity(ctx, branch)
	if err != nil {
		return time.Time{}, err
	}
	ref := "refs/heads/" + branch
	for _, entry := range activity {
		if entry.Ref != ref || !controlplane.IsBranchPush(entry.Type) {
			continue
		}
		// The feed is newest first and can lag. A move predating the
		// observation of a different head cannot date the current push.
		if entry.After == checks.Head && entry.Timestamp.After(checks.PreviousHeadObservedAt) &&
			!entry.Timestamp.After(checks.FirstObservedAt) {
			return entry.Timestamp.UTC(), nil
		}
		break
	}
	return time.Time{}, nil
}

func checkResult(conclusion string) ciResult {
	switch conclusion {
	case "success", "neutral", "skipped":
		return ciPass
	case "failure", "timed_out":
		return ciFail
	case "action_required":
		return ciError
	default:
		return ciWait
	}
}

func runnerGateResult(result controlplane.GateResult) ciResult {
	switch result.Status {
	case "pass":
		return ciPass
	case "fail":
		return ciFail
	default:
		return ciError
	}
}

func gateErrorRepeated(current controlplane.RecordedGateResult, results []controlplane.RecordedGateResult, attempts []controlplane.AttemptRecord) bool {
	earliest := current.Generation
	for _, result := range slices.Backward(results) {
		if result.Name != current.Name || result.Generation >= current.Generation {
			continue
		}
		if runnerGateResult(result.GateResult) != ciError || !sameGate(result.Definition, current.Definition) || result.Error != current.Error {
			break
		}
		earliest = result.Generation
	}
	// A delivery can leave the head unchanged, in which case the gate still
	// has its original evidence and the delivery is newer than that evidence.
	for _, attempt := range slices.Backward(attempts) {
		if attempt.Generation <= earliest {
			break
		}
		if (attempt.Role == implementer || attempt.Role == debugger) && attempt.Outcome == measures.OutcomeDone &&
			appliedAuthor(attempt) && !workflowDiscovery(attempt) {
			return true
		}
	}
	return false
}

func applyCheckFacts(f *Facts, gates []ciGateResult) {
	f.ChecksPassed = true
	f.ChecksFailed = false
	for _, gate := range gates {
		f.ChecksPassed = f.ChecksPassed && gate.Result == ciPass
		f.ChecksFailed = f.ChecksFailed || gate.Result == ciFail || gate.Result == ciError
	}
}

type ciReport struct {
	head  string
	gates []ciGateResult
	jobs  []int64
	text  string
	files map[string][]byte
}

type failedGate struct {
	result ciGateResult
	run    github.MergeCheckRun
	jobs   []github.MergeCheckRun
}

// The WorkItem controller processes one item at a time. Bound the total
// time a report can spend fetching optional log attachments.
const ciLogBudget = 5 * time.Second

func (r reconciler) failedChecks(ctx context.Context, id string, checks *headChecks, runs []github.MergeCheckRun) (ciReport, error) {
	report := ciReport{head: checks.Head, gates: checks.Gates, files: make(map[string][]byte)}
	type suiteKey struct {
		app          string
		suite, runID int64
	}
	reported := make(map[suiteKey]bool)
	var failures []failedGate
	for _, result := range checks.Gates {
		if result.Attempt != "" {
			failures = append(failures, failedGate{result: result})
			continue
		}
		switch result.Result {
		case ciError:
			failures = append(failures, failedGate{result: result})
		case ciFail:
			index := slices.IndexFunc(runs, func(run github.MergeCheckRun) bool { return run.ID == result.RunID })
			if index < 0 {
				return ciReport{}, fmt.Errorf("missing observation for check run %d", result.RunID)
			}
			gate := runs[index]
			failure := failedGate{result: result, run: gate}
			suite := suiteKey{app: gate.AppSlug, suite: gate.SuiteID}
			if suite.suite == 0 {
				suite.runID = gate.ID
			}
			// Keep each gate's summary. The first gate for a suite carries
			// the shared job failures and log paths.
			if !reported[suite] {
				reported[suite] = true
				failure.jobs = failedSuiteJobs(gate, runs)
				for _, job := range failure.jobs {
					report.jobs = append(report.jobs, job.ID)
				}
			}
			failures = append(failures, failure)
		}
	}
	if cached, ok := r.ciReports[id]; ok && cached.head == report.head &&
		slices.Equal(cached.gates, report.gates) && slices.Equal(cached.jobs, report.jobs) {
		return cached, nil
	}
	// Finish annotation reads before starting the shared download window
	// for signed log URLs.
	annotations := make(map[int64]*github.CheckAnnotation)
	for _, failure := range failures {
		for _, job := range failure.jobs[:min(len(failure.jobs), target.MaxCheckFailures)] {
			annotation, err := r.repo.FirstFailureAnnotation(ctx, job.ID)
			if err != nil {
				return ciReport{}, fmt.Errorf("read annotations for check run %d: %w", job.ID, err)
			}
			annotations[job.ID] = annotation
		}
	}
	logCtx, cancel := context.WithTimeout(ctx, ciLogBudget)
	defer cancel()
	var blocks []string
	for _, failure := range failures {
		gate := failure.result
		if gate.Attempt != "" {
			attempt, err := r.store.Attempt(ctx, gate.Attempt)
			if err != nil {
				return ciReport{}, err
			}
			block, err := gateReportText(attempt)
			if err != nil {
				return ciReport{}, err
			}
			blocks = append(blocks, fmt.Sprintf("Gate %s\n\n%s", gate.Gate, block))
			continue
		}
		if gate.Result == ciError {
			operation := fmt.Sprintf("CI gate %q (check %q)", gate.Gate, gate.Check)
			blocks = append(blocks, target.RenderError(operation, gate.Problem))
			continue
		}
		block, err := r.renderFailedGate(ctx, logCtx, failure, annotations, report.files)
		if err != nil {
			return ciReport{}, err
		}
		blocks = append(blocks, block)
	}
	if !apitransport.FitLeaseFiles(report.files, nil) {
		return ciReport{}, fmt.Errorf("CI logs cannot fit the %d byte lease files limit", apitransport.MaxLeaseFilesSize)
	}
	report.text = strings.Join(blocks, "\n")
	r.ciReports[id] = report
	return report, nil
}

func failedSuiteJobs(gate github.MergeCheckRun, runs []github.MergeCheckRun) []github.MergeCheckRun {
	latest := make(map[string]github.MergeCheckRun)
	for _, run := range runs {
		sameSuite := gate.SuiteID != 0 && run.SuiteID == gate.SuiteID && run.AppSlug == gate.AppSlug
		if (sameSuite || run.ID == gate.ID) && run.ID > latest[run.Name].ID {
			latest[run.Name] = run
		}
	}
	var jobs []github.MergeCheckRun
	for _, name := range slices.Sorted(maps.Keys(latest)) {
		if job := latest[name]; checkResult(job.Conclusion) == ciFail {
			jobs = append(jobs, job)
		}
	}
	return jobs
}

func (r reconciler) renderFailedGate(ctx, logCtx context.Context, gate failedGate, annotations map[int64]*github.CheckAnnotation, files map[string][]byte) (string, error) {
	var failures []target.CheckFailure
	var paths []string
	for _, run := range gate.jobs[:min(len(gate.jobs), target.MaxCheckFailures)] {
		failure := target.CheckFailure{Name: run.Name, Message: "No failure annotation or job log."}
		var missingLog string
		if run.AppSlug == target.GitHubActionsApp {
			err := logCtx.Err()
			var log []byte
			if err == nil {
				log, err = r.repo.JobLog(logCtx, run.ID, apitransport.MaxLeaseFilesSize)
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			var status *github.StatusError
			switch {
			case err == nil:
				name := fmt.Sprintf("ci-%d-%s.log", len(files)+1, checkLogSlug(run.Name))
				files[name] = log
				paths = append(paths, sandboxlayout.OutDir+"/"+name)
				failure.Message = strings.Join(logread.Tail(log), "\n")
			case errors.As(err, &status) && (status.Status == http.StatusNotFound || status.Status == http.StatusGone):
				missingLog = "Job log unavailable."
			case errors.Is(err, context.DeadlineExceeded):
				missingLog = "Job log unavailable within the download deadline."
			default:
				return "", fmt.Errorf("read log for check run %d: %w", run.ID, err)
			}
		}
		annotation := annotations[run.ID]
		if annotation != nil {
			failure.Message, failure.Path, failure.Line = annotation.Message, annotation.Path, annotation.Line
		}
		if missingLog != "" {
			if annotation == nil {
				failure.Message = missingLog
			} else {
				failure.Message = missingLog + " " + failure.Message
			}
		}
		failures = append(failures, failure)
	}
	summary := fmt.Sprintf("Gate %s, check %s (%s): %s", gate.result.Gate, gate.result.Check, gate.result.Conclusion, gate.run.Title)
	report := target.NewFailedCheckReport(summary, failures)
	report.Omitted += len(gate.jobs) - len(failures)
	return report.Render(paths...), nil
}

var unsafeLogName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func checkLogSlug(name string) string {
	name = unsafeLogName.ReplaceAllString(name, "-")
	return name[:min(len(name), 80)]
}
