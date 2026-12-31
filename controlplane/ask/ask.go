// Package ask runs sealed Decision batches as read-only role leases.
package ask

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

type Asker struct {
	store  *controlplane.Store
	leases *controlplane.Leases
	pacing *budget.Budget
}

func New(store *controlplane.Store, leases *controlplane.Leases, pacing *budget.Budget) *Asker {
	return &Asker{store: store, leases: leases, pacing: pacing}
}

func (a *Asker) Send(ctx context.Context, batch decisions.Batch) error {
	_, _, err := a.findOrPost(ctx, batch)
	return err
}

func (a *Asker) Result(ctx context.Context, batch decisions.Batch) (json.RawMessage, bool, error) {
	return a.findOrPost(ctx, batch)
}

func (a *Asker) findOrPost(ctx context.Context, batch decisions.Batch) (json.RawMessage, bool, error) {
	// The hash keeps the lease identity path-safe and outside issue WorkItems.
	sum := sha256.Sum256([]byte(batch.ID))
	id := fmt.Sprintf("ask-%x", sum[:16])
	attempts, err := a.store.WorkItemAttempts(ctx, id)
	if err != nil {
		return nil, false, err
	}
	generation := int64(1)
	if len(attempts) != 0 {
		generation = attempts[len(attempts)-1].Generation + 1
	}
	for _, attempt := range attempts {
		if attempt.EnvironmentError != "" {
			continue // The attempt never started.
		}
		if attempt.State == measures.StateOpen {
			return nil, false, nil
		}
		if attempt.State == measures.StateSettled && attempt.Settlement == measures.SettlementApplied && attempt.Outcome == measures.OutcomeDone {
			return attempt.Result, true, nil
		}
		return nil, true, nil
	}

	profile, available := a.pacing.Choose(roles.DecisionRole, 0, nil, "")
	_, head, configured := a.store.Target()
	if !available || !configured {
		return nil, false, nil
	}
	charged := make([]int, 0, len(batch.Items))
	seen := make(map[int]bool, len(batch.Items))
	for _, item := range batch.Items {
		if issue := item.Question.Target; !seen[issue] {
			charged = append(charged, issue)
			seen[issue] = true
		}
	}
	// Want replaces queued demand for this ID. If a grant raced the read,
	// the generation check rejects this demand even after that grant expires.
	err = a.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{
			WorkItem:  id,
			Role:      roles.DecisionRole,
			Profile:   profile.String(),
			StartHead: head,
			Charged:   charged,
			Rates:     a.pacing.Rates(profile),
		},
		Owner:      controlplane.Decision,
		Generation: generation,
		Expires:    batch.Deadline,
		Slots:      map[string]int{"agent": 1},
		Brief:      renderBrief(batch),
	})
	return nil, false, err
}

func renderBrief(batch decisions.Batch) string {
	var brief strings.Builder
	fmt.Fprintf(&brief, "Decision kind: %s\n", field.CodeSpan(batch.Kind))
	if batch.Context != "" {
		fmt.Fprintf(&brief, "\nShared context\n\n%s\n", field.CodeBlock(batch.Context))
	}
	for _, item := range batch.Items {
		q := item.Question
		fmt.Fprintf(&brief, "\n## Question %d\n\nTarget: #%d\nRule: %s\n\n%s\n\nOptions\n",
			item.Position, q.Target, field.CodeSpan(q.Rule), field.CodeBlock(q.Text))
		for _, option := range q.Options {
			fmt.Fprintf(&brief, "- %s\n", field.CodeSpan(option))
		}
		fmt.Fprintf(&brief, "\nDefault: %s\nMaintainer allowed: %t\n", field.CodeSpan(q.Default), q.Escalation != "")
		if len(q.Links) != 0 {
			brief.WriteString("Links:")
			for _, link := range q.Links {
				fmt.Fprintf(&brief, " #%d", link)
			}
			brief.WriteByte('\n')
		}
	}
	return brief.String()
}
