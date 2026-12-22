package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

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

func (r reconciler) stepJourney(ctx context.Context, key controlplane.Key, item itemRecord, f Facts, cfg target.Config) (time.Duration, error) {
	if !item.JourneyRequired || item.Journey == nil || f.PR == nil || f.PR.Closed || f.PR.Merged || f.IssueClosed || f.Hold || f.Unanswered || r.budget == nil {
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
			if attempt != nil {
				if busy(*attempt) {
					return 0, nil
				}
				run.State, run.Runner = "error", attempt.Runner
				return 0, r.removalConflict(key, r.saveItemProgress(ctx, key, &row, item))
			}
		case "failed":
			if run.JudgeGeneration == 0 || len(run.Judgements) == 0 {
				return 0, r.dispatchJourneyJudge(ctx, key, &row, item, run, f)
			}
			if run.Filing || run.blockingReal() || !run.environment() {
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
			StartHead: run.Head, Profile: profile.String(), Rates: r.budget.Rates(profile),
		},
		Generation: run.Generation, Brief: brief.String(), JourneySetup: &run.Setup,
		Slots: map[string]int{"agent": 1, "vm": run.Setup.Nodes}, Labels: cfg.Journeys.Requires,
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

func journeyFiles(calls []apitransport.WorldCall) map[string][]byte {
	data, _ := json.MarshalIndent(calls, "", "  ")
	return map[string][]byte{journeyRecordFile: data}
}

func (r reconciler) dispatchJourneyJudge(ctx context.Context, key controlplane.Key, row *controlplane.Resource, item itemRecord, run *journeyRun, f Facts) error {
	if attempt := findRemovalAttempt(f.Attempts, run.JudgeGeneration, controlplane.KindRole, journeyJudge, run.Head); attempt != nil && run.matchesJudge(*attempt) {
		if !busy(*attempt) {
			return r.settleJourneyJudge(ctx, key, item, *row, run, f.Attempts, *attempt)
		}
		return nil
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
	fmt.Fprintf(&brief, "\n## Failed journey\n\n%s\nRead the recorded calls in %s/%s.\nThe world was not kept; the hold has expired. Make no world calls.\n", field.CodeBlock(string(data)), sandboxlayout.OutDir, journeyRecordFile)
	run.JudgeGeneration = nextGeneration(f.Attempts)
	if err := r.saveItemProgress(ctx, key, row, item); err != nil {
		return r.removalConflict(key, err)
	}
	files := journeyFiles(calls)
	apitransport.FitLeaseFiles(files, nil)
	// The stored generation fences a repeated judge dispatch.
	return r.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem: key.ID, Role: journeyJudge, Charged: []int{item.Issue},
			StartHead: run.Head, BriefPR: run.PR, BriefPRHead: run.Head,
			Profile: profile.String(), Rates: r.budget.Rates(profile),
		},
		Generation: run.JudgeGeneration, Brief: brief.String(), Slots: map[string]int{"agent": 1},
		Files: files, TrimFileTails: true, P0: f.P0,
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
		if run.Generation != attempt.Generation || run.Head != attempt.StartHead {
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
	if result.State == filing.Filed || result.State == filing.Refused {
		run.Filing = false
		if !run.blockingReal() && !run.environment() && !slices.ContainsFunc(run.Judgements, func(j journeyJudgement) bool { return j.Answer != "real" }) && report.allPassed() {
			run.State = "passed"
		}
		if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
			return 0, r.removalConflict(key, err)
		}
	}
	return after, nil
}

func (report journeyReport) allPassed() bool {
	for _, outcome := range report.Outcomes {
		if outcome.Status != "pass" {
			return false
		}
	}
	return true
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
	line, err := field.NewLine(evidencePrefix(title, field.LineCap), field.LineCap)
	if err != nil {
		return filing.Draft{}, err
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Journey on PR #%d at %s, runner %q.\n", run.PR, run.Head, run.Runner)
	cited := make(map[string]bool)
	for _, j := range judgements {
		surprise := report.Surprises[j.Surprise-1]
		data, _ := json.Marshal(surprise)
		fmt.Fprintf(&body, "\nSurprise %d: %s\nJudge: %s\n", j.Surprise, data, j.Reason)
		if surprise.Call != nil {
			cited[*surprise.Call] = true
		}
		for _, explained := range surprise.Explains {
			n, _ := strconv.Atoi(explained)
			for _, call := range report.Outcomes[n-1].Calls {
				cited[call] = true
			}
		}
	}
	for _, call := range calls {
		if cited[strconv.FormatUint(call.Number, 10)] {
			data, _ := json.Marshal(call)
			fmt.Fprintf(&body, "\n%s\n", data)
		}
	}
	for _, call := range calls {
		if !cited[strconv.FormatUint(call.Number, 10)] {
			status, _ := json.Marshal(call.ExitStatus)
			fmt.Fprintf(&body, "\nCall %d (%q %q): %q %q, exit %s", call.Number, call.Position, call.Kind, call.Tool, call.Arguments, status)
		}
	}
	suffix := "\n\n" + acceptance
	if section != "" {
		suffix = "\n\n**" + section + ":** " + acceptance
	}
	content := body.String()
	if len(content)+len(suffix) > field.ProseCap {
		omitted := "\nAdditional evidence is held in the journey record."
		content = evidencePrefix(content, max(0, field.ProseCap-len(suffix)-len(omitted))) + omitted
	}
	prose, err := field.NewProse(content+suffix, field.ProseCap)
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
	fmt.Fprintf(&brief, "\n## Failed journey\n\nRead the recorded calls in %s/%s.\n", sandboxlayout.OutDir, journeyRecordFile)
	for _, j := range run.Judgements {
		if j.Blocking && j.Answer == "real" {
			data, _ := json.Marshal(report.Surprises[j.Surprise-1])
			fmt.Fprintf(&brief, "\nSurprise %d: %s\nJudge: %s\n", j.Surprise, data, j.Reason)
		}
	}
	job.Brief += brief.String()
	if job.Resume != "" {
		job.ResumeBrief += brief.String()
	}
	if job.Files == nil {
		job.Files = make(map[string][]byte)
	}
	job.Files[journeyRecordFile] = journeyFiles(calls)[journeyRecordFile]
	apitransport.FitLeaseFiles(job.Files, nil)
	job.TrimFileTails = true
	return nil
}
