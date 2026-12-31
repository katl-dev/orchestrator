// Package authortest writes the implementer results that tests script agents
// with.
package authortest

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// Template is the implementer's role template.
var Template = sync.OnceValue(func() *roles.Template {
	tmpl, err := roles.Load("implementer")
	if err != nil {
		panic(err)
	}
	return tmpl
})

// Render writes r in the shape of the implementer's template, from the result
// type the rest of kindling reads, so that fixtures state what they mean and not
// the template's nulls.
func Render(r author.ImplementerResult) (string, error) {
	out := map[string]any{
		"status":     r.Status,
		"summary":    nil,
		"commit":     nil,
		"risks":      nil,
		"decisions":  nil,
		"follow_ups": nil,
		"need":       nil,
		"met":        nil,
		"journey":    nil,
		"workflow":   nil,
	}
	switch r.Status {
	case ledger.OutcomeDone:
		out["summary"] = r.Summary
		out["commit"] = map[string]any{"subject": r.CommitSubject, "body": r.CommitBody}
		out["risks"] = []string{}
		out["decisions"] = answers.NonNil(r.Decisions)
		out["follow_ups"] = answers.RenderFollowUps(r.Drafts)
	case "stopped":
		out["need"] = templateNeedOf(r.Need)
	case ledger.OutcomeMet:
		out["met"] = map[string]any{"account": r.Met.Account, "references": answers.NonNil(r.Met.Refs)}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	if err := Template().Validate(b, roles.Context{}); err != nil {
		return "", fmt.Errorf("fixture is not in the template's shape: %w\n%s", err, b)
	}
	out["change"], out["owners"], out["repairs"] = r.Change, r.Owners, r.Repairs
	b, err = json.Marshal(out)
	return string(b), err
}

func templateNeedOf(n ledger.Need) map[string]any {
	out := map[string]any{
		"kind":      n.Kind,
		"missing":   n.Summary,
		"blocks":    nil,
		"why":       nil,
		"issue":     nil,
		"commands":  nil,
		"tried":     nil,
		"state":     nil,
		"concluded": nil,
		"suggest":   nil,
		"category":  nil,
		"scope":     nil,
		"steps":     nil,
	}
	if n.Issue != 0 {
		out["issue"] = n.Issue
	}
	switch n.Kind {
	case ledger.NeedEnvironment:
		out["commands"] = n.Tools
	case ledger.NeedHandover:
		out["tried"], out["state"], out["concluded"], out["suggest"] = n.What, n.State, n.Why, n.Suggest
	case ledger.NeedMaintainer:
		out["blocks"], out["why"], out["category"], out["steps"] = n.What, n.Why, n.Category, n.Do
		if n.Scope != "" {
			out["scope"] = n.Scope
		}
	default:
		out["blocks"], out["why"] = n.What, n.Why
	}
	return out
}
