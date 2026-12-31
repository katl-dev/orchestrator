package filing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

const recentWindow = 30 * 24 * time.Hour

func (p *pass) validate() string {
	if len(p.batch.Drafts) > p.filer.cfg.MaxBatch {
		// Apply the cap only when the batch still has a draft to decide.
		for _, draft := range p.batch.Drafts {
			if p.Drafts[draft.Key] == nil {
				return fmt.Sprintf("The batch has %d drafts, above the cap of %d.", len(p.batch.Drafts), p.filer.cfg.MaxBatch)
			}
		}
	}
	seen := make(map[string]bool, len(p.batch.Drafts))
	for i, draft := range p.batch.Drafts {
		switch {
		case !issues.ValidDraftKey(draft.Key):
			return fmt.Sprintf("Draft %d needs a key of lower-case words joined by hyphens, at most 64 characters.", i+1)
		case seen[draft.Key]:
			return fmt.Sprintf("Draft key %s occurs more than once.", field.CodeSpan(draft.Key))
		}
		seen[draft.Key] = true
		if p.Drafts[draft.Key] != nil {
			continue // A saved key's payload and decision are authoritative.
		}
		if strings.TrimSpace(draft.Title.Markdown()) == "" || strings.TrimSpace(draft.Body.Markdown()) == "" {
			return fmt.Sprintf("Draft %s needs a title and body.", field.CodeSpan(draft.Key))
		}
		switch draft.Kind {
		case "task", "design", "spike":
		default:
			return fmt.Sprintf("Draft %s must be a task, design or spike.", field.CodeSpan(draft.Key))
		}
		if draft.Workflow != nil {
			if err := draft.Workflow.Validate(draft.Kind); err != nil {
				return fmt.Sprintf("Draft %s has an invalid workflow. %s.", field.CodeSpan(draft.Key), err)
			}
		}
	}
	return ""
}

func (p *pass) decide(ctx context.Context) (refusal string, err error) {
	var pending []Draft
	for _, draft := range p.batch.Drafts {
		if p.Drafts[draft.Key] == nil {
			pending = append(pending, draft)
		}
	}
	if len(pending) == 0 {
		return "", nil
	}
	cfg, _, ok := p.filer.store.Target()
	if !ok {
		return "", errors.New("filing requires an active target configuration")
	}
	// Validate required sections before reading the corpus. Intake owns the
	// rule, including the target's configured section name.
	validation := issues.NewIntake(cfg.Intake, nil)
	var spike int
	if p.batch.Investigation != "" {
		spike = p.batch.Source
	}
	for _, draft := range pending {
		if draft.Priority != "" && cfg.Priority.Rank(draft.Priority) == 0 {
			return fmt.Sprintf("Draft %s has unlisted priority %s.", field.CodeSpan(draft.Key), field.CodeSpan(draft.Priority)), nil
		}
		outcome, err := validation.Decide(draft.intakeDraft(spike), nil)
		if err != nil {
			return "", err
		}
		if outcome.Refused != "" {
			return draftRefusal(draft, outcome), nil
		}
	}

	parent := p.Parent
	if len(p.Drafts) == 0 && p.batch.Home != 0 {
		parent, err = p.filer.gh.IssueParent(ctx, p.batch.Home)
		if err != nil {
			return "", fmt.Errorf("read default parent of #%d: %w", p.batch.Home, err)
		}
	}
	corpus, err := p.corpus(ctx, cfg.Labels, cfg.Work.ReadyLabel, parent, spike)
	if err != nil {
		return "", err
	}

	intake := issues.NewIntake(cfg.Intake, corpus)
	planned := make(map[string]*draftRecord, len(pending))
	var repoLabels []string
	var readLabels bool
	var events []string
	for _, draft := range pending {
		outcome, err := decideDraft(intake, draft, spike)
		if err != nil {
			return "", err
		}
		if outcome.Refused != "" {
			return draftRefusal(draft, outcome), nil
		}
		rec := &draftRecord{Match: outcome.Use, Resembles: outcome.Resembles, Reasons: outcome.Reasons}
		if draft.Workflow != nil {
			workflow := *draft.Workflow
			rec.Workflow = &workflow
		}
		if outcome.File {
			if draft.Priority != "" {
				if err := p.planPriority(rec, cfg.Priority, draft.Priority); err != nil {
					return "", err
				}
			}
			rec.Labels, _ = cfg.Labels.KindLabels(draft.Kind, draft.Defect, nil)
			if draft.Kind == "task" && draft.NoPlan {
				rec.Labels = append(rec.Labels, issues.NoPlanLabel)
			}
			if rec.Workflow != nil && len(cfg.Labels.UserFacing) != 0 {
				rec.Labels = append(rec.Labels, cfg.Labels.UserFacing[0])
			}
			if len(draft.Areas) != 0 {
				if !readLabels {
					repoLabels, err = p.filer.gh.RepositoryLabels(ctx)
					if err != nil {
						return "", fmt.Errorf("read filing labels: %w", err)
					}
					readLabels = true
				}
				areaLabels, dropped := cfg.Labels.Areas(draft.Areas, repoLabels)
				rec.Labels = append(rec.Labels, areaLabels...)
				if len(dropped) != 0 {
					events = append(events, fmt.Sprintf("draft %s dropped unknown areas %q", draft.Key, dropped))
				}
			}
		}
		if err := p.planWrite(draft, rec); err != nil {
			return fmt.Sprintf("Draft %s cannot be filed. %s.", field.CodeSpan(draft.Key), err), nil
		}
		planned[draft.Key] = rec
	}

	if p.batch.Found && cfg.ReleaseCycle() {
		p.filer.foundMu.Lock()
		defer p.filer.foundMu.Unlock()
		if err := p.allotFoundWork(ctx, cfg, pending, planned); err != nil {
			return "", err
		}
	}

	// Commit the entire plan together. A retry must use the saved matches
	// even if, for example, a matched issue has closed in the meantime.
	p.Parent = parent
	if p.Drafts == nil {
		p.Drafts = planned
	} else {
		maps.Copy(p.Drafts, planned)
	}
	p.RefusalReleased = false
	return "", p.save(ctx, Filing, strings.Join(append([]string{"drafts decided"}, events...), ". "))
}

func draftRefusal(draft Draft, outcome issues.Outcome) string {
	return fmt.Sprintf("Draft %s was refused. %s.", field.CodeSpan(draft.Key), field.Neutralise(outcome.Refused))
}

func (d Draft) intakeDraft(spike int) issues.Draft {
	// Leave Parent unset so a sibling under the default parent can match.
	return issues.Draft{
		Text:   issues.Text{Title: d.Title.Markdown(), Body: d.Body.Markdown()},
		Kind:   d.Kind,
		Defect: d.Defect,
		For:    spike,
	}
}

func decideDraft(intake *issues.Intake, draft Draft, spike int) (issues.Outcome, error) {
	d := draft.intakeDraft(spike)
	if len(draft.Decisions) != 0 {
		choices := slices.Clone(draft.Decisions)
		var invalid bool
		for i, choice := range choices {
			reason, err := field.NewLine(choice.Reason, field.LineCap)
			if err != nil {
				invalid = true
				break
			}
			choices[i].Reason = reason.Markdown()
		}
		if !invalid {
			outcome, err := intake.Decide(d, choices)
			if err == nil && len(outcome.Pending) == 0 {
				return outcome, nil
			}
		}
	}
	return intake.Decide(d, intake.Default(d))
}

func (p *pass) corpus(ctx context.Context, labels issues.Labels, ready string, parent github.IssueRef, spike int) ([]issues.Issue, error) {
	found, err := p.filer.gh.IssuesForIntake(ctx, p.now.Add(-recentWindow))
	if err != nil {
		return nil, fmt.Errorf("read issues for filing intake: %w", err)
	}
	app, err := p.filer.gh.AppAccountID(ctx)
	if err != nil {
		return nil, err
	}
	skipRelease, err := release.IssueSkipper(ctx, p.filer.store, app)
	if err != nil {
		return nil, err
	}
	skip := map[int]bool{p.batch.Source: true, p.batch.Home: true}
	if strings.EqualFold(parent.Repository, p.filer.store.Identity().Repository) {
		skip[parent.Number] = true
	}
	batchKeys := make(map[string]bool, len(p.batch.Drafts))
	for _, draft := range p.batch.Drafts {
		batchKeys[p.markerKey(draft.Key)] = true
		if rec := p.Drafts[draft.Key]; rec != nil && rec.Match == 0 {
			skip[rec.Standing] = true
		}
	}

	var corpus []issues.Issue
	for _, issue := range found {
		if skip[issue.Number] || skipRelease(issue) {
			continue
		}
		facts := labels.Read(slices.Collect(maps.Keys(issue.Labels)), issue.Type)
		if facts.Kind == "epic" {
			continue
		}
		body := issue.Body
		origin, _ := LoopOrigin(issue, app)
		batchID, key, source, hasOrigin := parseOriginMarkerKey(origin)
		if hasOrigin {
			if batchKeys[origin] {
				continue
			}
			body = strings.TrimRight(body, "\r\n \t")
			body = body[:strings.LastIndexByte(body, '\n')+1]
		}
		admitted, err := p.filer.admitter.IssueAdmitted(ctx, issue, ready)
		if err != nil {
			return nil, err
		}
		if !admitted {
			continue
		}
		var filedFor int
		if hasOrigin {
			body, err = p.filer.withoutFiledWorkflow(ctx, batchID, key, body)
			if err != nil {
				return nil, err
			}
			if source == spike {
				filedFor = spike
			}
		}
		closed := issue.State == "CLOSED"
		corpus = append(corpus, issues.Issue{
			Number: issue.Number,
			Closed: closed,
			Recent: closed,
			Bug:    facts.Defect,
			For:    filedFor,
			Text:   issues.Text{Title: issue.Title, Body: body},
		})
	}
	return corpus, nil
}

// withoutFiledWorkflow removes the display prefix owned by a saved original
// draft. The caller has verified the App's origin marker. Only an exact
// rendering from the store is removed, preserving the issue's current text,
// including any maintainer edits to it.
func (f *Filer) withoutFiledWorkflow(ctx context.Context, batchID, key, body string) (string, error) {
	row, err := f.store.Get(ctx, controlplane.Key{Kind: controlplane.Filing, ID: batchID})
	if err != nil {
		return "", err
	}
	if row.Revision == 0 {
		return body, nil
	}
	var filed record
	if err := json.Unmarshal(row.Data, &filed); err != nil {
		return "", err
	}
	if rec := filed.Drafts[key]; rec != nil && rec.Match == 0 && rec.Workflow != nil && !rec.Create.IntentAt.IsZero() {
		body = WithoutWorkflow(body, *rec.Workflow)
	}
	return body, nil
}

// WithoutWorkflow removes the prefix filing puts before an original draft's
// text to display its workflow. A prefix edited since filing is current issue
// text, so it stays.
func WithoutWorkflow(body string, filed roles.OperatorWorkflow) string {
	return strings.TrimPrefix(body, filed.Markdown())
}
