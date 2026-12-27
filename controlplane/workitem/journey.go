package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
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

type journeyRun struct {
	Generation      int64              `json:"generation"`
	PR              int                `json:"pr"`
	Head            string             `json:"head"`
	SpecGeneration  int64              `json:"spec_generation"`
	Setup           target.UpSetup     `json:"setup"`
	Runner          string             `json:"runner,omitempty"`
	Avoid           []string           `json:"avoid,omitempty"`
	State           string             `json:"state"`
	JudgeGeneration int64              `json:"judge_generation,omitempty"`
	Judgements      []journeyJudgement `json:"judgements,omitempty"`
	Filing          bool               `json:"filing,omitempty"`
	FilingRefused   bool               `json:"filing_refused,omitempty"`
	Invalid         bool               `json:"invalid,omitempty"`
}

type journeyJudgement struct {
	Surprise int    `json:"surprise"`
	Answer   string `json:"answer"`
	Reason   string `json:"reason"`
	Blocking bool   `json:"blocking"`
}

type journeyReport struct {
	Outcomes []struct {
		Expected string   `json:"expected"`
		Status   string   `json:"status"`
		Observed string   `json:"observed"`
		Calls    []string `json:"calls"`
	} `json:"outcomes"`
	Surprises []struct {
		Call       *string  `json:"call"`
		Observed   string   `json:"observed"`
		Expected   string   `json:"expected"`
		Severity   string   `json:"severity"`
		Explains   []string `json:"explains"`
		Repeated   string   `json:"repeated"`
		Reproduced *string  `json:"reproduced"`
	} `json:"surprises"`
	FailedState *string `json:"failed_state"`
}

// Journeys provide release evidence independently of merge readiness.
// The merge queue's own judge still participates in the delivery phase.
func (f Facts) journeyAttempt(attempt controlplane.AttemptRecord) bool {
	if attempt.Role == journeyRunner {
		return true
	}
	if attempt.Role != journeyJudge {
		return false
	}
	return slices.ContainsFunc(f.journeyRuns, func(run journeyRun) bool {
		return run.matchesJudge(attempt)
	})
}

func (run journeyRun) matchesJudge(attempt controlplane.AttemptRecord) bool {
	return run.JudgeGeneration == attempt.Generation && run.Head == attempt.StartHead && run.PR == attempt.BriefPR
}

func (run *journeyRun) needsJudge() bool {
	return run != nil && run.State == "failed" && len(run.Judgements) == 0
}

func (run journeyRun) blockingReal() bool {
	return slices.ContainsFunc(run.Judgements, func(j journeyJudgement) bool {
		return j.Blocking && j.Answer == "real"
	})
}

func (run journeyRun) environment() bool {
	return slices.ContainsFunc(run.Judgements, func(j journeyJudgement) bool { return j.Answer == "environment" })
}

func (item itemRecord) currentJourney(pr *PRFact) *journeyRun {
	if pr == nil || item.Journey == nil {
		return nil
	}
	for i := len(item.JourneyRuns) - 1; i >= 0; i-- {
		run := &item.JourneyRuns[i]
		if run.PR == pr.Number && run.Head == pr.Head && run.SpecGeneration == item.Journey.Generation {
			return run
		}
	}
	return nil
}

func (r reconciler) journeyItem(ctx context.Context, key controlplane.Key) (itemRecord, controlplane.Resource, error) {
	row, err := r.store.Get(ctx, key)
	var item itemRecord
	if err == nil {
		err = json.Unmarshal(row.Data, &item)
	}
	return item, row, err
}

func (r reconciler) canRunJourney(item itemRecord, f Facts) bool {
	return item.JourneyRequired && item.Journey != nil && f.PR != nil && !f.PR.Closed && !f.PR.Merged &&
		!f.IssueClosed && !f.Hold && !f.Unanswered && r.budget != nil
}

func (r reconciler) stepJourney(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config, configCommit string) (time.Duration, error) {
	if !r.canRunJourney(item, f) {
		return 0, nil
	}
	// Reload the revision after advance's phase write.
	item, row, err := r.journeyItem(ctx, key)
	if err != nil {
		return 0, err
	}
	if !item.JourneyRequired || item.Journey == nil {
		r.store.Requeue(key)
		return 0, nil
	}
	run := item.currentJourney(f.PR)
	if run != nil && run.State == "passed" {
		return 0, nil
	}
	admitted, err := r.material.HeadAdmitted(ctx, key, Branch(item.Issue), f.PR.Head)
	if err != nil || !admitted {
		return 0, err
	}
	next := nextGeneration(f.Attempts)
	if run != nil {
		switch run.State {
		case "pending":
			attempt := findRemovalAttempt(f.Attempts, run.Generation, controlplane.KindRole, journeyRunner, run.Head)
			if attempt != nil && attempt.BriefPR == run.PR {
				if busy(*attempt) {
					return 0, nil
				}
				run.State, run.Runner = "error", attempt.Runner
				return 0, r.removalConflict(key, r.saveItemProgress(ctx, key, &row, item))
			}
		case "failed":
			if run.needsJudge() || run.Filing || run.FilingRefused || run.blockingReal() || !run.environment() {
				return 0, nil
			}
		}
	}
	if run == nil || run.State != "pending" {
		var failures int
		var avoid []string
		for _, earlier := range item.JourneyRuns {
			if earlier.PR != f.PR.Number || earlier.Head != f.PR.Head {
				continue
			}
			if earlier.State == "error" || earlier.environment() {
				failures++
				if earlier.Runner != "" && !slices.Contains(avoid, earlier.Runner) {
					avoid = append(avoid, earlier.Runner)
				}
			}
		}
		if failures >= 3 {
			return 0, nil
		}
		nodes, ok := item.Journey.Spec.NodeCount()
		if !ok {
			return 0, errors.New("invalid stored journey node count")
		}
		item.JourneyRuns = append(item.JourneyRuns, journeyRun{
			PR: f.PR.Number, Head: f.PR.Head, SpecGeneration: item.Journey.Generation,
			Setup: target.UpSetup{Nodes: int(nodes), Config: item.Journey.Spec.Config},
			State: "pending", Avoid: avoid,
		})
		run = &item.JourneyRuns[len(item.JourneyRuns)-1]
	}
	profileRole := journeyRunner
	if item.Journey.Spec.Mode == "exploratory" {
		profileRole += "-exploratory"
	}
	profile, ok := r.budget.Choose(profileRole, 0, nil)
	if !ok {
		return 0, nil
	}
	var brief strings.Builder
	if err := appendJourneySpec(&brief, item.Journey.Spec); err != nil {
		return 0, err
	}
	// A replay uses the recorded generation unless another job consumed it.
	run.Generation = next
	if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
		return 0, r.removalConflict(key, err)
	}
	return 0, r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem: key.ID, Role: journeyRunner, Charged: []int{item.Issue},
			StartHead: run.Head, BriefPR: run.PR, BriefPRHead: run.Head,
			Profile: profile.String(), Rates: r.budget.Rates(profile),
		},
		Generation: run.Generation, Brief: brief.String(), JourneySetup: &run.Setup,
		JourneyConfigCommit: configCommit,
		Slots:               map[string]int{"agent": 1, "vm": run.Setup.Nodes}, Labels: cfg.Journeys.Requires,
		AvoidRunners: run.Avoid, P0: f.P0,
	})
}

func (r reconciler) journeyEvidence(ctx context.Context, run journeyRun, attempts []controlplane.AttemptRecord) (journeyReport, []apitransport.WorldCall, error) {
	var report journeyReport
	attempt := findRemovalAttempt(attempts, run.Generation, controlplane.KindRole, journeyRunner, run.Head)
	if attempt == nil {
		return report, nil, errors.New("journey attempt missing")
	}
	if err := json.Unmarshal(attempt.Result, &report); err != nil {
		return report, nil, err
	}
	calls, err := r.store.AttemptWorldCalls(ctx, attempt.ID)
	return report, calls, err
}

// journeyCalls puts cited calls first, in evidence order. The remaining calls
// keep their order in the record.
func (report journeyReport) journeyCalls(calls []apitransport.WorldCall, judgements []journeyJudgement) ([]apitransport.WorldCall, int) {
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
	allOutcomes := judgements == nil
	if allOutcomes {
		judgements = make([]journeyJudgement, len(report.Surprises))
		for i := range judgements {
			judgements[i].Surprise = i + 1
		}
	}
	for _, j := range judgements {
		if call := report.Surprises[j.Surprise-1].Call; call != nil {
			cite(*call)
		}
	}
	for _, j := range judgements {
		for _, explained := range report.Surprises[j.Surprise-1].Explains {
			n, _ := strconv.Atoi(explained)
			for _, number := range report.Outcomes[n-1].Calls {
				cite(number)
			}
		}
	}
	if allOutcomes {
		for _, outcome := range report.Outcomes {
			for _, number := range outcome.Calls {
				cite(number)
			}
		}
	}
	cited := len(ordered)
	for _, call := range calls {
		add(call.Number)
	}
	return ordered, cited
}

// journeyFile fits complete JSON entries, leaving room for failed-check
// files in a fix lease. A large cited entry falls back to a numbered summary.
func journeyFile(calls []apitransport.WorldCall, cited int) ([]byte, bool) {
	const limit = apitransport.MaxLeaseFilesSize / 2
	data := []byte{'['}
	limited := false
	for i, call := range calls {
		remaining := limit - len(data) - 2 // comma and closing bracket
		room := remaining
		entry, _ := json.Marshal(call)
		if i < cited {
			// Reserve space for a summary of each later cited call.
			room -= 256 * (cited - i - 1)
			if len(entry) > room {
				limited = true
				entry, _ = json.Marshal(struct {
					Number  uint64 `json:"number"`
					Summary string `json:"truncated_details"`
				}{call.Number, evidencePrefix(journeyCallLine(call), max(0, (room-64)/6))})
			}
		}
		if len(entry) > remaining {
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
	return fmt.Sprintf("Call %d (%q %q): %q %q, exit %s", call.Number, call.Position, call.Kind, call.Tool, call.Arguments, status)
}

func appendJourneyRecordNote(brief *strings.Builder, limited bool) {
	fmt.Fprintf(brief, "Read the recorded calls in %s/%s.\n", sandboxlayout.OutDir, journeyRecordFile)
	if limited {
		brief.WriteString("The file prioritizes cited calls. Large entries may be summarized and other calls omitted.\n")
	}
}

func (r reconciler) dispatchJourneyJudge(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item itemRecord, run *journeyRun, f Facts) error {
	if attempt := findRemovalAttempt(f.Attempts, run.JudgeGeneration, controlplane.KindRole, journeyJudge, run.Head); attempt != nil && run.matchesJudge(*attempt) {
		if !busy(*attempt) {
			return r.settleJourneyJudge(ctx, key, item, *row, run, f.Attempts, *attempt)
		}
		return nil
	}
	// A recorded run does not establish admission for a new attempt.
	admitted, err := r.prWorkAdmitted(ctx, key, item.Issue, f.PR, run.Head)
	if err != nil || !admitted {
		return err
	}
	profile, ok := r.budget.Choose(journeyJudge, 0, nil)
	if !ok {
		return nil
	}
	report, calls, err := r.journeyEvidence(ctx, *run, f.Attempts)
	if err != nil {
		return err
	}
	var brief strings.Builder
	if err := appendJourneySpec(&brief, item.Journey.Spec); err != nil {
		return err
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintf(&brief, "\n## Failed journey\n\n%s\n", field.CodeBlock(string(data)))
	ordered, cited := report.journeyCalls(calls, nil)
	record, limited := journeyFile(ordered, cited)
	appendJourneyRecordNote(&brief, limited)
	brief.WriteString("The world was not kept; the hold has expired. Make no world calls.\n")
	run.JudgeGeneration = nextGeneration(f.Attempts)
	if err := r.saveItemProgress(ctx, key, row, item); err != nil {
		return r.removalConflict(key, err)
	}
	// The stored generation fences a repeated judge dispatch.
	return r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem: key.ID, Role: journeyJudge, Charged: []int{item.Issue},
			StartHead: run.Head, BriefPR: run.PR, BriefPRHead: run.Head,
			Profile: profile.String(), Rates: r.budget.Rates(profile),
		},
		Generation: run.JudgeGeneration, Brief: brief.String(), Slots: map[string]int{"agent": 1},
		Files: map[string][]byte{journeyRecordFile: record}, P0: f.P0,
	})
}

func (r reconciler) settleJourneyRun(ctx context.Context, key controlplane.Key, attempt controlplane.AttemptRecord) error {
	item, row, err := r.journeyItem(ctx, key)
	if err != nil {
		return err
	}
	invalid := true
	for i := range item.JourneyRuns {
		run := &item.JourneyRuns[i]
		if run.Generation != attempt.Generation || run.Head != attempt.StartHead || run.PR != attempt.BriefPR {
			continue
		}
		if run.State == "pending" {
			invalid = false
			run.Runner, run.State = attempt.Runner, "error"
			if attempt.Outcome == measures.OutcomeDone && attempt.EnvironmentError == "" {
				calls, err := r.store.AttemptWorldCalls(ctx, attempt.ID)
				if err != nil {
					return err
				}
				kinds := make(map[int]string, len(calls))
				for _, call := range calls {
					kinds[int(call.Number)] = call.Kind
				}
				template, err := roles.Load(journeyRunner)
				if err != nil {
					return err
				}
				var report journeyReport
				invalid = template.Validate(attempt.Result, roles.Context{CallKinds: kinds}) != nil || json.Unmarshal(attempt.Result, &report) != nil
				if !invalid && item.Journey != nil && item.Journey.Generation == run.SpecGeneration {
					invalid = len(report.Outcomes) != len(item.Journey.Spec.Expect)
					if !invalid {
						for i, outcome := range report.Outcomes {
							if outcome.Expected != item.Journey.Spec.Expect[i] {
								invalid = true
								break
							}
						}
					}
				}
				if !invalid {
					run.State = "passed"
					// Deliberate duplication: runner.disposeJourneyWorld applies
					// the same failure rule to decide whether to keep the world.
					// Share the result decoder when another consumer needs it.
					if len(report.Surprises) != 0 || !report.allPassed() {
						run.State = "failed"
					}
				}
			}
			run.Invalid = invalid
			if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
				return r.removalConflict(key, err)
			}
		}
		invalid = run.Invalid
		break
	}
	if invalid {
		_, err = r.store.SettleFailed(ctx, attempt.ID)
	} else {
		_, err = r.store.SettleApplied(ctx, attempt.ID)
	}
	return err
}

func (r reconciler) settleJourneyJudge(ctx context.Context, key controlplane.Key, item itemRecord, row controlplane.Resource, run *journeyRun, attempts []controlplane.AttemptRecord, attempt controlplane.AttemptRecord) error {
	if len(run.Judgements) == 0 {
		report, _, err := r.journeyEvidence(ctx, *run, attempts)
		if err != nil {
			return err
		}
		result, valid := decodeJudgement(attempt)
		valid = valid && result.Cause == nil && len(result.Judgements) == len(report.Surprises)
		if valid {
			for i, j := range result.Judgements {
				if j.Surprise != strconv.Itoa(i+1) || len(j.Calls) != 0 {
					valid = false
					break
				}
			}
		}
		for i, surprise := range report.Surprises {
			j := journeyJudgement{Surprise: i + 1, Answer: "real", Reason: "The Journey judge produced no valid verdict.", Blocking: surprise.Severity == "blocking"}
			if valid {
				j.Answer, j.Reason = result.Judgements[i].Answer, result.Judgements[i].Reason
			}
			run.Judgements = append(run.Judgements, j)
			run.Filing = run.Filing || j.Answer == "environment" || j.Answer == "real" && !j.Blocking
		}
		if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
			return r.removalConflict(key, err)
		}
	}
	if attempt.State == measures.StateEnded {
		_, err := r.store.SettleApplied(ctx, attempt.ID)
		return err
	}
	return nil
}

func (r reconciler) fileJourney(ctx context.Context, key controlplane.Key, index int, attempts []controlplane.AttemptRecord, cfg target.Config) (time.Duration, error) {
	item, row, err := r.journeyItem(ctx, key)
	if err != nil {
		return 0, err
	}
	run := &item.JourneyRuns[index]
	if !run.Filing {
		return 0, nil
	}
	if r.filer == nil {
		return 0, errors.New("journey cause filing is unavailable")
	}
	report, calls, err := r.journeyEvidence(ctx, *run, attempts)
	if err != nil {
		return 0, err
	}
	var drafts []filing.Draft
	var environments []journeyJudgement
	for _, j := range run.Judgements {
		switch {
		case j.Answer == "environment":
			environments = append(environments, j)
		case j.Answer == "real" && !j.Blocking:
			draft, err := journeyDraft(*run, report, calls, []journeyJudgement{j}, cfg.Intake.RequiredSection, false)
			if err != nil {
				return 0, err
			}
			drafts = append(drafts, draft)
		}
	}
	if len(environments) != 0 {
		draft, err := journeyDraft(*run, report, calls, environments, cfg.Intake.RequiredSection, true)
		if err != nil {
			return 0, err
		}
		drafts = append(drafts, draft)
	}
	// Filing reconciles the same stable keys after a lost response or restart.
	result, after, err := r.filer.File(ctx, filing.Batch{Source: run.PR, Home: item.Issue, Drafts: drafts})
	if err != nil {
		return 0, err
	}
	switch result.State {
	case filing.Filed:
		if len(result.Issues) != len(drafts) || slices.ContainsFunc(result.Issues, func(issue int) bool { return issue <= 0 }) {
			return 0, errors.New("journey filing has no standing issue for each draft")
		}
		// A filed batch can still be watching for a duplicate comment.
		if after > 0 {
			return after, nil
		}
		run.Filing = false
		if !run.blockingReal() && !run.environment() && !slices.ContainsFunc(run.Judgements, func(j journeyJudgement) bool { return j.Answer != "real" }) && report.allPassed() {
			run.State = "passed"
		}
	case filing.Refused:
		run.Filing, run.FilingRefused = false, true
	default:
		return after, nil
	}
	return after, r.removalConflict(key, r.saveItemProgress(ctx, key, &row, item))
}

func (report journeyReport) allPassed() bool {
	for _, outcome := range report.Outcomes {
		if outcome.Status != "pass" {
			return false
		}
	}
	return true
}

func journeyProsePrefix(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	for i := range value {
		limit--
		if limit == 0 {
			return value[:i] + "…"
		}
	}
	return value
}

// Marshal can leave controls such as DEL in JSON strings. Escape them for
// intake, which accepts a narrower text format.
func journeyProseJSON(value any) string {
	data, _ := json.Marshal(value)
	var text strings.Builder
	for _, c := range string(data) {
		if unicode.IsControl(c) {
			fmt.Fprintf(&text, "\\u%04x", c)
		} else {
			text.WriteRune(c)
		}
	}
	return text.String()
}

func journeyDraft(run journeyRun, report journeyReport, calls []apitransport.WorldCall, judgements []journeyJudgement, section string, environment bool) (filing.Draft, error) {
	key := fmt.Sprintf("journey-%d-surprise-%d", run.Generation, judgements[0].Surprise)
	title := fmt.Sprintf("Journey surprise on PR #%d: %s", run.PR, report.Surprises[judgements[0].Surprise-1].Observed)
	acceptance := "The reported surprise no longer occurs when the user repeats the journey."
	if environment {
		key = fmt.Sprintf("journey-%d-environment", run.Generation)
		title = fmt.Sprintf("Journey environment failure on runner %s", run.Runner)
		acceptance = "The runner can execute the reported journey without the machine fault."
	}
	// Keep the title on one line and retain the acceptance section when evidence
	// exceeds intake's text limit. The full record remains in the store.
	title = strings.Join(strings.Fields(title), " ")
	line, err := field.NewLine(journeyProsePrefix(title, field.LineCap), field.LineCap)
	if err != nil {
		return filing.Draft{}, err
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Journey on PR #%d at %s, runner %q.\n", run.PR, run.Head, run.Runner)
	suffix := "\n\n" + acceptance
	if section != "" {
		suffix = "\n\n**" + section + ":** " + acceptance
	}
	const omitted = "\nAdditional evidence is held in the journey record."
	remaining := field.ProseCap - utf8.RuneCountInString(body.String()+suffix+omitted)
	ordered, cited := report.journeyCalls(calls, judgements)
	// Keep space for call evidence even when observations and diagnoses are long.
	detailsRoom := remaining
	if len(ordered) > 0 {
		detailsRoom /= 2
	}
	limited := false
	write := func(value string, room int) int {
		line := journeyProsePrefix(value, room)
		body.WriteString(line)
		limited = limited || line != value
		n := utf8.RuneCountInString(line)
		remaining -= n
		return n
	}
	for i, j := range judgements {
		share := detailsRoom / (len(judgements) - i)
		surprise := fmt.Sprintf("\nSurprise %d: %s", j.Surprise, journeyProseJSON(report.Surprises[j.Surprise-1]))
		// A quoted, single-line diagnosis cannot open a Markdown fence.
		reason := "\nJudge: " + strconv.Quote(j.Reason)
		spent := write(surprise, share-min(share/2, utf8.RuneCountInString(reason)))
		spent += write(reason, share-spent)
		detailsRoom -= spent
	}
	for i, call := range ordered {
		line := "\n" + journeyCallLine(call)
		room := remaining
		if i < cited {
			room /= cited - i
			full := fmt.Sprintf("\nCall %d: %s", call.Number, journeyProseJSON(call))
			if utf8.RuneCountInString(full) <= room {
				line = full
			} else {
				limited = true
			}
		}
		if room < len("\nCall ")+1 {
			limited = true
			break
		}
		write(line, room)
	}
	if limited {
		body.WriteString(omitted)
	}
	body.WriteString(suffix)
	prose, err := field.NewProse(body.String(), field.ProseCap)
	if err != nil {
		return filing.Draft{}, err
	}
	return filing.Draft{Key: key, Title: line, Body: prose, Kind: "task", Defect: !environment}, nil
}

func (r reconciler) appendJourneyFix(ctx context.Context, job *controlplane.Job, item itemRecord, f Facts) error {
	run := item.currentJourney(f.PR)
	if run == nil {
		return nil
	}
	report, calls, err := r.journeyEvidence(ctx, *run, f.Attempts)
	if err != nil {
		return err
	}
	var brief strings.Builder
	brief.WriteString("\n## Failed journey\n\n")
	var blocking []journeyJudgement
	for _, j := range run.Judgements {
		if j.Blocking && j.Answer == "real" {
			data, _ := json.Marshal(report.Surprises[j.Surprise-1])
			fmt.Fprintf(&brief, "\nSurprise %d: %s\nJudge: %s\n", j.Surprise, data, j.Reason)
			blocking = append(blocking, j)
		}
	}
	ordered, cited := report.journeyCalls(calls, blocking)
	record, limited := journeyFile(ordered, cited)
	appendJourneyRecordNote(&brief, limited)
	job.Brief += brief.String()
	if job.Resume != "" {
		job.ResumeBrief += brief.String()
	}
	if job.Files == nil {
		job.Files = make(map[string][]byte)
	} else {
		job.Files = maps.Clone(job.Files)
	}
	job.Files[journeyRecordFile] = record
	job.WholeFiles = append(job.WholeFiles, journeyRecordFile)
	if !apitransport.FitLeaseFiles(job.Files, nil, job.WholeFiles...) {
		return errors.New("failed checks and journey evidence cannot fit in the lease")
	}
	return nil
}
