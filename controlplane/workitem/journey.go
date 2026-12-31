package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	journeyjudge "github.com/katl-dev/orchestrator/controlplane/judge"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

const (
	journeyRunner     = "journey-runner"
	journeyRecordFile = "journey-record.json"
)

type journeyState string

const (
	journeyPending journeyState = "pending"
	journeyPassed  journeyState = "passed"
	journeyFailed  journeyState = "failed"
	journeyError   journeyState = "error"
)

type journeyRun struct {
	Generation      int64              `json:"generation"`
	PR              int                `json:"pr"`
	Head            string             `json:"head"`
	Selection       journeySelection   `json:"selection"`
	State           journeyState       `json:"state"`
	JudgeGeneration int64              `json:"judge_generation,omitempty"`
	Judgements      []journeyJudgement `json:"judgements,omitempty"`
	Filing          string             `json:"filing,omitempty"`
}

type journeyJudgement struct {
	Surprise int    `json:"surprise"`
	Answer   string `json:"answer"`
	Reason   string `json:"reason"`
	Blocking bool   `json:"blocking"`
}

func (j journeyJudgement) blockingReal() bool {
	return j.Blocking && j.Answer == "real"
}

func (j journeyJudgement) nonblockingReal() bool {
	return !j.Blocking && j.Answer == "real"
}

func (j journeyJudgement) environment() bool {
	return j.Answer == "environment"
}

type journeyReport struct {
	Outcomes []struct {
		Expected string   `json:"expected"`
		Status   string   `json:"status"`
		Observed string   `json:"observed"`
		Calls    []string `json:"calls"`
	} `json:"outcomes"`
	Surprises   []journeySurprise `json:"surprises"`
	FailedState *string           `json:"failed_state"`
}

type journeySurprise struct {
	Call       *string  `json:"call"`
	Observed   string   `json:"observed"`
	Expected   string   `json:"expected"`
	Severity   string   `json:"severity"`
	Explains   []string `json:"explains"`
	Repeated   string   `json:"repeated"`
	Reproduced *string  `json:"reproduced"`
}

func (run journeyRun) matches(attempt controlplane.AttemptRecord) bool {
	return attempt.Role == journeyRunner && attempt.Generation == run.Generation &&
		attempt.BriefPR == run.PR && attempt.StartHead == run.Head
}

func judgesJourney(attempt controlplane.AttemptRecord) bool {
	return attempt.Role == journeyjudge.Role && attempt.BriefPR != 0
}

func (run journeyRun) matchesJudge(attempt controlplane.AttemptRecord) bool {
	return judgesJourney(attempt) && run.JudgeGeneration != 0 &&
		run.JudgeGeneration == attempt.Generation && run.Head == attempt.StartHead && run.PR == attempt.BriefPR
}

func (run journeyRun) needsJudge() bool {
	return run.State == journeyFailed && len(run.Judgements) == 0
}

func (item itemRecord) journeyToJudge(f Facts, phase Phase) *journeyRun {
	if f.PR == nil || !f.PR.Merged && (f.PR.Closed || f.IssueClosed) ||
		f.Hold || f.Unanswered || phase == WaitBlockers {
		return nil
	}
	for i, run := range item.JourneyRuns {
		if run.needsJudge() && run.PR == f.PR.Number && run.Head == f.PR.Head {
			return &item.JourneyRuns[i]
		}
	}
	return nil
}

func (item itemRecord) currentJourney(pr int, head string) *journeyRun {
	for i, run := range slices.Backward(item.JourneyRuns) {
		if run.PR == pr && run.Head == head && run.Selection.Generation == item.Journey.Generation {
			return &item.JourneyRuns[i]
		}
	}
	return nil
}

func (item itemRecord) journeyToFix(pr *PRFact) *journeyRun {
	if pr == nil || pr.Closed || pr.Merged {
		return nil
	}
	// A replacement spec cannot clear a defect observed on this head.
	run := item.latestJourneyResult(pr.Number, pr.Head)
	if run != nil && slices.ContainsFunc(run.Judgements, journeyJudgement.blockingReal) {
		return run
	}
	return nil
}

func (item itemRecord) latestJourneyResult(pr int, head string) *journeyRun {
	for i, run := range slices.Backward(item.JourneyRuns) {
		if run.PR == pr && run.Head == head && run.State != journeyPending && run.State != journeyError {
			return &item.JourneyRuns[i]
		}
	}
	return nil
}

// journeyCanProgress includes a rerun waiting for its environment fault issue.
// The caller supplies a selected spec and the head it can run on.
func (item itemRecord) journeyCanProgress(pr int, head string, merged bool, reset int64) bool {
	if merged {
		// A new spec cannot invalidate the merged head's pass or blocking defect.
		run := item.latestJourneyResult(pr, head)
		if run != nil && (run.State == journeyPassed || slices.ContainsFunc(run.Judgements, journeyJudgement.blockingReal)) {
			return false
		}
	}
	if item.journeyFailuresOnHead(head, reset) >= 3 {
		return false
	}
	run := item.currentJourney(pr, head)
	if run == nil {
		return true
	}
	switch run.State {
	case journeyPending, journeyError:
		return true
	case journeyFailed:
		return (run.issuesStand() || run.needsFiling()) &&
			slices.ContainsFunc(run.Judgements, journeyJudgement.environment) &&
			!slices.ContainsFunc(run.Judgements, journeyJudgement.blockingReal)
	default:
		return false
	}
}

func (item itemRecord) journeyFailuresOnHead(head string, reset int64) int {
	failures := 0
	for _, run := range item.JourneyRuns {
		if run.Generation > reset && run.Head == head &&
			(run.State == journeyError || slices.ContainsFunc(run.Judgements, journeyJudgement.environment)) {
			failures++
		}
	}
	return failures
}

// MergedJourneyPassed reads the result for the final head in the caller's PR snapshot.
// Inject it into the Release controller to avoid an import cycle through scope.
func MergedJourneyPassed(ctx context.Context, store *controlplane.Store, pr github.PR) (bool, error) {
	issue, ok := BranchIssue(pr.HeadRef)
	if !ok || pr.IsCrossRepository || !pr.Merged && pr.State != "MERGED" || pr.Number <= 0 || pr.HeadOID == "" {
		return false, nil
	}
	item, _, err := loadJourneyItem(ctx, store, controlplane.IssueKey(issue))
	if err != nil {
		return false, err
	}
	run := item.latestJourneyResult(pr.Number, pr.HeadOID)
	return run != nil && run.State == journeyPassed, nil
}

func loadJourneyItem(ctx context.Context, store *controlplane.Store, key controlplane.Key) (itemRecord, controlplane.Resource, error) {
	row, err := store.Get(ctx, key)
	var item itemRecord
	if err == nil && row.Revision != 0 {
		err = json.Unmarshal(row.Data, &item)
	}
	return item, row, err
}

func (r reconciler) stepJourney(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Journeys) error {
	if !item.JourneyRequired || item.Journey == nil || f.PR == nil || f.PR.Closed && !f.PR.Merged ||
		len(cfg.Up) == 0 || r.budget == nil {
		return nil
	}
	// Reload the revision after advance's phase write.
	selection := item.Journey.Generation
	item, row, err := loadJourneyItem(ctx, r.store, key)
	if err != nil {
		return err
	}
	if !item.JourneyRequired || item.Journey == nil || item.Journey.Generation != selection {
		r.store.Requeue(key)
		return nil
	}
	if !item.journeyCanProgress(f.PR.Number, f.PR.Head, f.PR.Merged, f.resetThrough(math.MaxInt64)) {
		return nil
	}
	run := item.currentJourney(f.PR.Number, f.PR.Head)
	if run != nil && (run.State == journeyFailed && !run.issuesStand() ||
		run.State == journeyPending && slices.ContainsFunc(f.Attempts, run.matches)) {
		return nil
	}
	var avoid []string
	for _, earlier := range item.JourneyRuns {
		if earlier.Head != f.PR.Head || !slices.ContainsFunc(earlier.Judgements, journeyJudgement.environment) {
			continue
		}
		if i := slices.IndexFunc(f.Attempts, earlier.matches); i >= 0 {
			runner := f.Attempts[i].Runner
			if runner != "" && !slices.Contains(avoid, runner) {
				avoid = append(avoid, runner)
			}
		}
	}
	if run == nil || run.State != journeyPending {
		item.JourneyRuns = append(item.JourneyRuns, journeyRun{
			PR:        f.PR.Number,
			Head:      f.PR.Head,
			Selection: *item.Journey,
			State:     journeyPending,
		})
		run = &item.JourneyRuns[len(item.JourneyRuns)-1]
	}
	spec := run.Selection.Spec
	profileRole := journeyRunner
	if spec.Mode == "exploratory" {
		profileRole = "journey-runner-exploratory"
	}
	profile, ok := r.budget.Choose(profileRole, 0, nil, "")
	if !ok {
		return nil
	}
	nodes, ok := spec.NodeCount()
	if !ok {
		return errors.New("invalid stored journey node count")
	}
	var brief strings.Builder
	if err := appendJourneySpec(&brief, spec); err != nil {
		return err
	}
	admitted, err := r.prWorkAdmitted(ctx, key, item.Issue, f.PR, run.Head)
	if err != nil || !admitted {
		return err
	}
	// The stored generation detects repeats. Keep it until an attempt has
	// consumed it, and save the intent before posting demand.
	run.Generation = max(run.Generation, nextGeneration(f.Attempts))
	if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
		return err
	}
	setup := target.UpSetup{Nodes: int(nodes), Config: spec.Config}
	return r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:    key.ID,
			Role:        journeyRunner,
			Charged:     []int{item.Issue},
			StartHead:   run.Head,
			BriefPR:     run.PR,
			BriefPRHead: run.Head,
			Profile:     profile.String(),
			Rates:       r.budget.Rates(profile),
		},
		Generation:   run.Generation,
		Brief:        brief.String(),
		JourneySetup: &setup,
		Slots:        map[string]int{"agent": 1, "vm": setup.Nodes},
		AvoidRunners: avoid,
		P0:           f.P0,
	})
}

func (r reconciler) recordJourneyRuns(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item *itemRecord, attempts []controlplane.AttemptRecord) error {
	changed := false
	for i := range item.JourneyRuns {
		run := &item.JourneyRuns[i]
		switch {
		case run.State == journeyPending:
			index := slices.IndexFunc(attempts, run.matches)
			if index < 0 || attempts[index].State == measures.StateOpen {
				continue
			}
			state, err := r.journeyResultState(ctx, *run, attempts[index])
			if err != nil {
				return err
			}
			run.State, changed = state, true
		case run.needsJudge():
			index := slices.IndexFunc(attempts, run.matchesJudge)
			if index < 0 || attempts[index].State == measures.StateOpen {
				continue
			}
			report, _, err := run.runnerReport(attempts)
			if err != nil {
				return err
			}
			run.recordJudgement(report, attempts[index])
			changed = true
		}
	}
	if changed {
		// State and judgements make recording safe to repeat before settlement.
		return r.saveItemProgress(ctx, key, row, *item)
	}
	return nil
}

func (r reconciler) journeyResultState(ctx context.Context, run journeyRun, attempt controlplane.AttemptRecord) (journeyState, error) {
	if attempt.Outcome != measures.OutcomeDone || attempt.EnvironmentError != "" {
		return journeyError, nil
	}
	calls, err := r.store.AttemptWorldCalls(ctx, attempt.ID)
	if err != nil {
		return "", err
	}
	kinds := make(map[int]string, len(calls))
	for _, call := range calls {
		kinds[int(call.Number)] = call.Kind
	}
	template, err := roles.Load(journeyRunner)
	if err != nil {
		return "", err
	}
	if err := template.ValidateStoredUnder(attempt.Result, roles.Context{CallKinds: kinds}); err != nil {
		return journeyError, nil
	}
	var report journeyReport
	expect := run.Selection.Spec.Expect
	if err := json.Unmarshal(attempt.Result, &report); err != nil || len(report.Outcomes) != len(expect) {
		return journeyError, nil
	}
	// Deliberate duplication: runner.disposeJourneyWorld applies the same
	// failure rule to keep the world. Share it when a third reader needs it.
	for i, outcome := range report.Outcomes {
		if outcome.Expected != expect[i] {
			return journeyError, nil
		}
	}
	if len(report.Surprises) != 0 || !report.allPassed() {
		return journeyFailed, nil
	}
	return journeyPassed, nil
}

func (r reconciler) settleJourneyRun(ctx context.Context, key controlplane.Key, attempt controlplane.AttemptRecord) error {
	item, _, err := loadJourneyItem(ctx, r.store, key)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(item.JourneyRuns, func(run journeyRun) bool { return run.matches(attempt) })
	if i < 0 || item.JourneyRuns[i].State == journeyError && attempt.Outcome == measures.OutcomeDone {
		_, err = r.store.SettleFailed(ctx, attempt.ID)
	} else {
		_, err = r.store.SettleApplied(ctx, attempt.ID)
	}
	return err
}

func (report journeyReport) allPassed() bool {
	for _, outcome := range report.Outcomes {
		if outcome.Status != "pass" {
			return false
		}
	}
	return true
}

func (run journeyRun) runnerReport(attempts []controlplane.AttemptRecord) (journeyReport, controlplane.AttemptRecord, error) {
	var report journeyReport
	i := slices.IndexFunc(attempts, run.matches)
	if i < 0 {
		return report, controlplane.AttemptRecord{}, errors.New("journey runner attempt missing")
	}
	attempt := attempts[i]
	err := json.Unmarshal(attempt.Result, &report)
	return report, attempt, err
}

func (r reconciler) dispatchJourneyJudge(ctx context.Context, key controlplane.Key, f Facts, phase Phase) error {
	item, row, err := loadJourneyItem(ctx, r.store, key)
	if err != nil {
		return err
	}
	run := item.journeyToJudge(f, phase)
	if run == nil {
		r.store.Requeue(key)
		return nil
	}
	if r.budget == nil {
		return nil
	}
	// A recorded run does not establish admission for a new attempt.
	admitted, err := r.prWorkAdmitted(ctx, key, item.Issue, f.PR, run.Head)
	if err != nil || !admitted {
		return err
	}
	profile, ok := r.budget.Choose(journeyjudge.Role, 0, nil, "")
	if !ok {
		return nil
	}
	report, runner, err := run.runnerReport(f.Attempts)
	if err != nil {
		return err
	}
	calls, err := r.store.AttemptWorldCalls(ctx, runner.ID)
	if err != nil {
		return err
	}
	ordered, cited := report.journeyCalls(calls)
	record, limited := journeyFile(ordered, cited)
	brief, err := run.judgeBrief(report, limited)
	if err != nil {
		return err
	}
	// The stored generation detects repeats across reconciliation and restart.
	run.JudgeGeneration = max(run.JudgeGeneration, nextGeneration(f.Attempts))
	if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
		return r.removalConflict(key, err)
	}
	return r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:    key.ID,
			Role:        journeyjudge.Role,
			Charged:     []int{item.Issue},
			StartHead:   run.Head,
			BriefPR:     run.PR,
			BriefPRHead: run.Head,
			Profile:     profile.String(),
			Rates:       r.budget.Rates(profile),
		},
		Generation: run.JudgeGeneration,
		Brief:      brief,
		Slots:      map[string]int{"agent": 1},
		Files:      map[string][]byte{journeyRecordFile: record},
		P0:         f.P0,
	})
}

func (run journeyRun) judgeBrief(report journeyReport, limited bool) (string, error) {
	var brief strings.Builder
	if err := appendJourneySpec(&brief, run.Selection.Spec); err != nil {
		return "", err
	}
	for i, surprise := range report.Surprises {
		data, err := json.MarshalIndent(surprise, "", "  ")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&brief, "\n## Surprise %d\n\n%s\n", i+1, field.CodeBlock(string(data)))
	}
	if err := report.appendEvidence(&brief, limited); err != nil {
		return "", err
	}
	brief.WriteString("The world was not kept. The hold has expired. Make no world calls.\n")
	return brief.String(), nil
}

func (report journeyReport) appendEvidence(brief *strings.Builder, limited bool) error {
	outcomes, err := json.MarshalIndent(report.Outcomes, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintf(brief, "\n## Outcomes\n\n%s\n", field.CodeBlock(string(outcomes)))
	if report.FailedState != nil {
		fmt.Fprintf(brief, "\n## failed_state\n\n%s\n", field.CodeBlock(*report.FailedState))
	}
	fmt.Fprintf(brief, "\nRead the recorded calls at %s/%s. The file contains no standard input or output.\n", sandboxlayout.OutDir, journeyRecordFile)
	if limited {
		brief.WriteString("The calls file was limited. Some calls are summarized or omitted.\n")
	}
	return nil
}

func (r reconciler) journeyFixEvidence(ctx context.Context, run journeyRun, attempts []controlplane.AttemptRecord) (string, []byte, error) {
	report, runner, err := run.runnerReport(attempts)
	if err != nil {
		return "", nil, err
	}
	calls, err := r.store.AttemptWorldCalls(ctx, runner.ID)
	if err != nil {
		return "", nil, err
	}
	var brief strings.Builder
	fmt.Fprintf(&brief, "\n## Failed journey on %s\n", run.Head)
	prioritized := report
	prioritized.Surprises = report.Surprises[:0:0]
	blocking := make([]bool, len(report.Surprises))
	for _, j := range run.Judgements {
		if !j.blockingReal() {
			continue
		}
		i := j.Surprise - 1
		surprise := report.Surprises[i]
		data, err := json.MarshalIndent(surprise, "", "  ")
		if err != nil {
			return "", nil, err
		}
		fmt.Fprintf(&brief, "\n### Surprise %d\n\n%s\n\nJudge's reason:\n\n%s\n", j.Surprise, field.CodeBlock(string(data)), field.CodeBlock(j.Reason))
		blocking[i] = true
		prioritized.Surprises = append(prioritized.Surprises, surprise)
	}
	for i, surprise := range report.Surprises {
		if !blocking[i] {
			prioritized.Surprises = append(prioritized.Surprises, surprise)
		}
	}
	ordered, cited := prioritized.journeyCalls(calls)
	record, limited := journeyFile(ordered, cited)
	if err := report.appendEvidence(&brief, limited); err != nil {
		return "", nil, err
	}
	return brief.String(), record, nil
}

// journeyCalls groups the citations in a validated runner report before the
// uncited calls. Outcome references in explains are one-based.
func (report journeyReport) journeyCalls(calls []apitransport.WorldCall) ([]apitransport.WorldCall, int) {
	return report.selectJourneyCalls(calls, report.Surprises, true)
}

// Select direct surprise calls first, then calls from the outcomes they explain.
func (report journeyReport) selectJourneyCalls(calls []apitransport.WorldCall, surprises []journeySurprise, includeOthers bool) ([]apitransport.WorldCall, int) {
	byNumber := make(map[uint64]apitransport.WorldCall, len(calls))
	for _, call := range calls {
		byNumber[call.Number] = call
	}
	ordered := make([]apitransport.WorldCall, 0, len(calls))
	add := func(number uint64) {
		if call, ok := byNumber[number]; ok {
			ordered = append(ordered, call)
			delete(byNumber, number)
		}
	}
	cite := func(text string) {
		number, _ := strconv.ParseUint(text, 10, 64)
		add(number)
	}
	for _, surprise := range surprises {
		if surprise.Call != nil {
			cite(*surprise.Call)
		}
	}
	for _, surprise := range surprises {
		for _, explained := range surprise.Explains {
			n, _ := strconv.Atoi(explained)
			for _, number := range report.Outcomes[n-1].Calls {
				cite(number)
			}
		}
	}
	if !includeOthers {
		return ordered, len(ordered)
	}
	for _, outcome := range report.Outcomes {
		for _, number := range outcome.Calls {
			cite(number)
		}
	}
	cited := len(ordered)
	for _, call := range calls {
		add(call.Number)
	}
	return ordered, cited
}

func journeyFile(calls []apitransport.WorldCall, cited int) ([]byte, bool) {
	const (
		limit          = apitransport.MaxLeaseFilesSize / 2
		summaryReserve = 256
	)
	data := []byte{'['}
	limited := false
	for i, call := range calls {
		remaining := limit - len(data) - 2 // comma and closing bracket
		entry, err := json.Marshal(call)
		if i < cited {
			// Reserve space for each later cited call's summary. At most
			// 20 surprises and 30 outcomes with 20 calls each cite calls.
			room := remaining - summaryReserve*(cited-i-1)
			if err != nil || len(entry) > room {
				limited = true
				// Allow for the object fields and worst-case JSON escaping.
				entry, _ = json.Marshal(struct {
					Number  uint64 `json:"number"`
					Summary string `json:"truncated_details"`
				}{call.Number, journeyjudge.EvidencePrefix(journeyCallLine(call), (min(room, 4*summaryReserve)-64)/6)})
			}
		} else if err != nil || len(entry) > remaining {
			limited = true
			continue
		}
		if len(data) > 1 {
			data = append(data, ',')
		}
		data = append(data, entry...)
	}
	return append(data, ']'), limited
}

func journeyCallLine(call apitransport.WorldCall) string {
	status, _ := json.Marshal(call.ExitStatus)
	var line strings.Builder
	fmt.Fprintf(&line, "%s (%q %q", journeyCallLabel(call), call.Position, call.Kind)
	if call.TimedOut {
		fmt.Fprintf(&line, ", %q", "timed out")
	}
	if call.Refusal != "" {
		fmt.Fprintf(&line, ", refusal %q", call.Refusal)
	}
	if call.Error != "" {
		fmt.Fprintf(&line, ", error %q", call.Error)
	}
	if call.Withheld {
		fmt.Fprintf(&line, ", %q", "withheld")
	}
	fmt.Fprintf(&line, "): %q %q, exit %s", call.Tool, call.Arguments, status)
	return line.String()
}

func journeyCallLabel(call apitransport.WorldCall) string {
	return fmt.Sprintf("Call %d", call.Number)
}

func (run *journeyRun) recordJudgement(report journeyReport, attempt controlplane.AttemptRecord) {
	result, valid := journeyjudge.Decode(attempt, roles.Context{})
	valid = valid && result.Covers(len(report.Surprises))
	for i, surprise := range report.Surprises {
		j := journeyJudgement{
			Surprise: i + 1,
			Answer:   "real",
			Reason:   journeyjudge.InvalidVerdict,
			Blocking: surprise.Severity == "blocking",
		}
		if valid {
			j.Answer, j.Reason = result.Judgements[i].Answer, result.Judgements[i].Reason
		}
		run.Judgements = append(run.Judgements, j)
	}
}
