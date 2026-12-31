package workitem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/target"
)

const journeyFilingStanding = "standing"

func (run journeyRun) issuesStand() bool {
	return run.Filing == journeyFilingStanding || run.Filing == string(filing.Filed)
}

func (run journeyRun) needsFiling() bool {
	return (run.Filing == "" || run.Filing == journeyFilingStanding) &&
		slices.ContainsFunc(run.Judgements, func(j journeyJudgement) bool {
			return j.environment() || j.nonblockingReal()
		})
}

// Filing may still have work while the item is held, merged or closed.
func (r reconciler) stepJourneyFilings(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	item, row, err := loadJourneyItem(ctx, r.store, key)
	if err != nil || row.Revision == 0 {
		return 0, err
	}
	if !slices.ContainsFunc(item.JourneyRuns, journeyRun.needsFiling) {
		return 0, nil
	}
	cfg, _, configured := r.store.Target()
	if !configured {
		return 0, nil
	}
	if r.filer == nil {
		return 0, errors.New("journey filing is unavailable")
	}
	attempts, err := r.store.WorkItemAttempts(ctx, key.ID)
	if err != nil {
		return 0, err
	}
	var after time.Duration
	for i := range item.JourneyRuns {
		run := &item.JourneyRuns[i]
		if !run.needsFiling() {
			continue
		}
		beforeFiling, beforeState := run.Filing, run.State
		next, err := r.fileJourney(ctx, item.Issue, run, attempts, cfg)
		after = controlplane.Sooner(after, next)
		if err != nil {
			return after, r.removalConflict(key, err)
		}
		if run.Filing != beforeFiling || run.State != beforeState {
			if err := r.saveItemProgress(ctx, key, &row, item); err != nil {
				return after, r.removalConflict(key, err)
			}
		}
	}
	return after, nil
}

func (r reconciler) fileJourney(ctx context.Context, home int, run *journeyRun, attempts []controlplane.AttemptRecord, cfg target.Config) (time.Duration, error) {
	report, runner, err := run.runnerReport(attempts)
	if err != nil {
		return 0, err
	}
	calls, err := r.store.AttemptWorldCalls(ctx, runner.ID)
	if err != nil {
		return 0, err
	}
	var drafts []filing.Draft
	var environments []journeyJudgement
	for _, j := range run.Judgements {
		switch {
		case j.environment():
			environments = append(environments, j)
		case j.nonblockingReal():
			drafts = append(drafts, journeyDraft(*run, runner.Runner, report, calls, []journeyJudgement{j}, cfg, false))
		}
	}
	if len(environments) != 0 {
		drafts = append(drafts, journeyDraft(*run, runner.Runner, report, calls, environments, cfg, true))
	}
	// The stable draft keys let filing detect a repeat after a restart or a lost response.
	result, after, err := r.filer.File(ctx, filing.Batch{Source: run.PR, Home: home, Drafts: drafts, Found: true})
	if err != nil {
		return after, err
	}
	switch result.State {
	case filing.Filed:
		if len(result.Issues) != len(drafts) {
			return after, errors.New("journey filing has no standing issue for each draft")
		}
		for i, issue := range result.Issues {
			if issue > 0 || issue == 0 && i < len(result.OverLimit) && result.OverLimit[i] {
				continue
			}
			return after, errors.New("journey filing has no standing issue for each draft")
		}
		run.Filing = string(filing.Filed)
		if after > 0 {
			run.Filing = journeyFilingStanding
		}
		if report.allPassed() && !slices.ContainsFunc(run.Judgements, func(j journeyJudgement) bool { return !j.nonblockingReal() }) {
			run.State = journeyPassed
		}
	case filing.Refused:
		if run.issuesStand() {
			run.Filing = string(filing.Filed)
		} else {
			run.Filing = string(filing.Refused)
		}
	}
	return after, nil
}

func journeyDraft(run journeyRun, runner string, report journeyReport, calls []apitransport.WorldCall, judgements []journeyJudgement, cfg target.Config, environment bool) filing.Draft {
	key := fmt.Sprintf("journey-%d-environment", run.Generation)
	title := "Journey environment failure on runner " + runner
	section := "The runner can execute the reported journey without the machine fault."
	if !environment {
		n := judgements[0].Surprise
		key = fmt.Sprintf("journey-%d-surprise-%d", run.Generation, n)
		title = "Journey: " + report.Surprises[n-1].Observed
		section = "The reported surprise no longer occurs when the user repeats the journey."
	}
	if name := cfg.Intake.RequiredSection; name != "" {
		section = fmt.Sprintf("**%s:** %s", name, section)
	}
	section = field.Neutralise(section)
	surprises := make([]journeySurprise, 0, len(judgements))
	for _, j := range judgements {
		surprises = append(surprises, report.Surprises[j.Surprise-1])
	}
	cited, _ := report.selectJourneyCalls(calls, surprises, false)
	budget := draftQuoteBudget(section, 2)
	header := journeyDraftText(fmt.Sprintf("PR #%d, head %s, runner %q", run.PR, run.Head, runner))
	header = reviewDraftExcerpt(header, budget/4)
	lines := journeyDraftCalls(header, cited, budget)
	observations := journeyDraftSurprises(surprises, judgements, budget)
	return filing.Draft{
		Key:      key,
		Title:    reviewLine(reviewDraftExcerpt(journeyDraftText(title), field.LineCap)),
		Body:     reviewDraftBody(section, lines, observations),
		Kind:     "task",
		Defect:   !environment,
		Priority: cfg.Priority.FoundWorkOption(),
	}
}

func journeyDraftText(value string) string {
	return field.Neutralise(strings.Join(strings.Fields(value), " "))
}

// A line after the first costs a newline as well as the quote prefix.
const draftQuotedLineOverhead = 1 + len(draftQuotePrefix)

func journeyDraftCalls(header string, calls []apitransport.WorldCall, budget int) string {
	room := budget - utf8.RuneCountInString(header) - len(draftQuotePrefix)
	minimum := 0
	for _, call := range calls {
		minimum += len(journeyCallLabel(call)) + draftQuotedLineOverhead
	}
	count := len(calls)
	var omitted string
	for minimum > room && count > 0 {
		count--
		minimum -= len(journeyCallLabel(calls[count])) + draftQuotedLineOverhead
		note := fmt.Sprintf("%d cited calls omitted.", len(calls)-count)
		room += len(omitted) - len(note)
		if omitted == "" {
			room -= draftQuotedLineOverhead
		}
		omitted = note
	}
	var prose strings.Builder
	prose.WriteString(header)
	for _, call := range calls[:count] {
		label := journeyCallLabel(call)
		line := journeyDraftText(journeyCallLine(call))
		prose.WriteByte('\n')
		prose.WriteString(label)
		prose.WriteString(reviewDraftExcerpt(strings.TrimPrefix(line, label), (room-minimum)/count))
	}
	if omitted != "" {
		prose.WriteByte('\n')
		prose.WriteString(omitted)
	}
	return prose.String()
}

func journeyDraftSurprises(surprises []journeySurprise, judgements []journeyJudgement, budget int) string {
	room := (budget+1)/len(surprises) - draftQuotedLineOverhead
	lines := make([]string, 0, len(surprises))
	const format = "Surprise %d (repeated: %s, reproduced: %s). Observed: %s. Expected: %s. Judge's reason: %s"
	for i, surprise := range surprises {
		reproduced := "unknown"
		if surprise.Reproduced != nil {
			reproduced = *surprise.Reproduced
		}
		j := judgements[i]
		fixed := fmt.Sprintf(format, j.Surprise, surprise.Repeated, reproduced, "", "", "")
		share := (room - utf8.RuneCountInString(fixed)) / 3
		lines = append(lines, fmt.Sprintf(format, j.Surprise, surprise.Repeated, reproduced,
			reviewDraftExcerpt(journeyDraftText(surprise.Observed), share),
			reviewDraftExcerpt(journeyDraftText(surprise.Expected), share),
			reviewDraftExcerpt(journeyDraftText(j.Reason), share)))
	}
	return strings.Join(lines, "\n")
}
