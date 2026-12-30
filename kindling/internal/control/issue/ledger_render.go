package issue

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func RenderLedger(l ledger.Ledger) string {
	var b strings.Builder
	b.WriteString("**Kindling ledger.** Recent attempts and recorded spend.\n\n")
	b.WriteString("| Started | Role | Profile | Outcome | Need | Turns | Tokens (input / cached input / cache write / output) | Cost |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	footer := fmt.Sprintf("\nTotal recorded spend: $%.2f", l.TotalSpend())
	const omitted = "\n\nOlder rows omitted."
	var rows []string
	size := b.Len() + len(footer) + len(omitted) + len(KeyMarker(KindLedger, "ledger")) + len("\n\n\n")
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		role := a.Role
		if a.Plan {
			role += " (plan)"
		}
		if a.Class().Is(ledger.KindNit) {
			role += " (nits)"
		}
		need := ""
		if a.Need != nil {
			need = a.Need.Kind
		}
		if a.Outcome == ledger.OutcomeEscalated && a.Statement != nil && a.Statement.URL != "" {
			need = "[statement](" + a.Statement.URL + ")"
		}
		// Kindling's own entries launch no agent, and older ledgers recorded no turns.
		turns := ""
		if len(a.Turns) > 0 {
			turns = strconv.Itoa(len(a.Turns))
		}
		tokens := "No recorded rates"
		if len(a.Usage) > 0 {
			var total agent.Usage
			for _, u := range a.Usage {
				ledger.AddTokens(&total, u.Tokens)
			}
			tokens = fmt.Sprintf("%d / %d / %d / %d", total.Input, total.CacheRead, total.CacheWrite, total.Output)
		}
		cost := fmt.Sprintf("$%.2f", a.Cost)
		if a.Outcome == ledger.OutcomeAbandoned {
			if len(a.Usage) == 0 && a.Cost == 0 {
				tokens, cost = "unknown", "unknown"
			} else {
				cost += " (incomplete)"
			}
		}
		row := fmt.Sprintf("| %s | %s | `%s` | %s | %s | %s | %s | %s |\n",
			a.Started.UTC().Format("2006-01-02 15:04"), role, a.Profile, Neutralise(a.Outcome), need, turns, tokens, cost)
		if size+len(row) > MaxCommentBody {
			break
		}
		rows = append(rows, row)
		size += len(row)
	}
	for i := len(rows) - 1; i >= 0; i-- {
		b.WriteString(rows[i])
	}
	if len(rows) < len(l.Attempts) {
		b.WriteString(omitted)
		b.WriteByte('\n')
	}
	b.WriteString(footer)
	return b.String()
}
