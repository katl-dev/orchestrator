package filing

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

func (p *pass) planPriority(rec *draftRecord, priority issues.Priority, option string) error {
	fields, read := p.filer.cache.IssueFields()
	if _, err := priority.CheckFields(fields, read); err != nil {
		return err
	}
	for _, field := range fields {
		if field.Name != priority.Field {
			continue
		}
		if field.DatabaseID <= 0 {
			return fmt.Errorf("priority field %q has no usable database ID", field.Name)
		}
		for _, name := range field.Options {
			if issues.SameLabel(name, option) {
				rec.Priority, rec.PriorityField, rec.PriorityFieldID = name, field.Name, field.DatabaseID
				return nil
			}
		}
	}
	return fmt.Errorf("priority field %q has no option %q", priority.Field, option)
}

func (rec *draftRecord) priorityValue() github.IssueFieldValue {
	return github.IssueFieldValue{FieldID: rec.PriorityFieldID, Value: rec.Priority}
}

func (p *pass) settlePriorities(ctx context.Context) error {
	for _, draft := range p.batch.Drafts {
		rec := p.Drafts[draft.Key]
		if rec.Standing == 0 || rec.Match != 0 || rec.Priority == "" || rec.PrioritySettled {
			continue
		}
		if err := p.settlePriority(ctx, rec); err != nil {
			return err
		}
		rec.PrioritySettled = true
		if err := p.save(ctx, Filing, ""); err != nil {
			return err
		}
	}
	return nil
}

func (p *pass) settlePriority(ctx context.Context, rec *draftRecord) error {
	issue, err := p.filer.cache.RefreshIssue(ctx, rec.Standing)
	if err != nil || issue.FieldValues[rec.PriorityField] != "" {
		return err
	}
	// A retry observes the value first, so even a lost response does not
	// cause another write over a priority that has appeared.
	if err := p.filer.gh.SetIssueField(ctx, rec.Standing, rec.priorityValue()); err != nil {
		return err
	}
	issue, err = p.filer.cache.RefreshIssue(ctx, rec.Standing)
	if err != nil {
		return err
	}
	if issue.FieldValues[rec.PriorityField] == "" {
		return fmt.Errorf("priority of #%d is not visible after setting it", rec.Standing)
	}
	return nil
}
