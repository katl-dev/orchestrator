package washup

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/measures"
)

type summary map[int]*summaryRow

type summaryRow struct {
	item
	outcomes    map[measures.Outcome]int
	escalations int
	answers     map[string]int
	spend       *itemSpend
	uncharged   float64
	longest     time.Duration
}

func newSummaryRow(i item) *summaryRow {
	return &summaryRow{item: i, outcomes: make(map[measures.Outcome]int), answers: make(map[string]int)}
}

func (s summary) row(i item) *summaryRow {
	if s[i.number] == nil {
		s[i.number] = newSummaryRow(i)
	}
	return s[i.number]
}

// Table renders a Markdown summary with one line per item and a totals line.
func (r Record) Table() string {
	items := make(summary)
	for _, section := range r.sections {
		section.render(items)
	}
	rows := slices.SortedFunc(maps.Values(items), func(a, b *summaryRow) int {
		return cmp.Or(cmp.Compare(a.milestone.Title, b.milestone.Title), cmp.Compare(a.number, b.number))
	})

	var table strings.Builder
	table.WriteString("| Item | Milestone | Done | Stopped | Failed | Escalations | Decisions by answer | Spend | Longest wait | Fix rounds | Queue removals | Failed checks / reruns | Findings after the cut |\n")
	table.WriteString("| --- | --- | ---: | ---: | ---: | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	totals := newSummaryRow(item{})
	totals.spend = &itemSpend{}
	for _, row := range rows {
		row.write(&table, fmt.Sprintf("#%d", row.number), tableCell(row.milestone.Title))
		for outcome, count := range row.outcomes {
			totals.outcomes[outcome] += count
		}
		for answer, count := range row.answers {
			totals.answers[answer] += count
		}
		totals.escalations += row.escalations
		if row.spend != nil {
			totals.spend.dollars += row.spend.dollars
		}
		totals.uncharged += row.uncharged
		totals.longest = max(totals.longest, row.longest)
	}
	totals.write(&table, "Total", "")
	return table.String()
}

func (r *summaryRow) write(table *strings.Builder, name, milestone string) {
	var answers []string
	for _, answer := range slices.Sorted(maps.Keys(r.answers)) {
		answers = append(answers, fmt.Sprintf("%s: %d", tableCell(answer), r.answers[answer]))
	}

	var spend string
	if r.spend != nil {
		spend = fmt.Sprintf("$%.2f", r.spend.dollars)
		if r.number != 0 {
			cap := "—"
			if r.spend.hasCap {
				cap = fmt.Sprintf("$%.2f", r.spend.cap)
			}
			spend += " / " + cap
		}
	}
	if r.uncharged != 0 {
		if spend != "" {
			spend += " + "
		}
		spend += fmt.Sprintf("$%.2f uncharged", r.uncharged)
	}
	var longest string
	if r.longest > 0 {
		longest = r.longest.String()
	}
	fmt.Fprintf(table, "| %s | %s | %d | %d | %d | %d | %s | %s | %s |  |  |  |  |\n",
		name, milestone, r.outcomes[measures.OutcomeDone], r.outcomes[measures.OutcomeStopped],
		r.outcomes[measures.OutcomeFailed], r.escalations, strings.Join(answers, ", "), spend, longest)
}

var cellEscapes = strings.NewReplacer("\\", "\\\\", "|", "\\|", "\r", " ", "\n", " ")

func tableCell(s string) string { return cellEscapes.Replace(field.Neutralise(s)) }
