package washup

import (
	"cmp"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/measures"
)

type attemptRow struct {
	evidence
	role, profile string
	outcome       measures.Outcome
	need, verdict string
}

type attemptSection struct {
	rows []attemptRow
}

func (s *attemptSection) collect(in inputs) {
	for _, a := range in.attempts {
		s.rows = append(s.rows, attemptRow{
			evidence: a.evidence,
			role:     a.record.Role,
			profile:  a.record.Profile,
			outcome:  a.record.Outcome,
			need:     a.record.Need,
			verdict:  a.record.Verdict,
		})
	}
	slices.SortStableFunc(s.rows, func(a, b attemptRow) int {
		return cmp.Or(cmp.Compare(a.role, b.role), cmp.Compare(a.profile, b.profile), cmp.Compare(a.outcome, b.outcome))
	})
}

func (s *attemptSection) render(table summary) {
	for _, attempt := range s.rows {
		table.row(attempt.item).outcomes[attempt.outcome]++
	}
}

type escalationRow struct {
	evidence
	category string
	pr       int
	wait     time.Duration
	hasWait  bool
}

type escalationSection struct {
	rows []escalationRow
}

func (s *escalationSection) collect(in inputs) {
	for _, h := range in.holds {
		released := firstEvent(h.events, string(decisions.Released), "")
		s.rows = append(s.rows, escalationRow{
			evidence: h.evidence,
			category: string(h.view.Category),
			pr:       h.view.PR,
			wait:     waitUntil(h.events[0].RecordedAt, released, in.end),
			hasWait:  true,
		})
	}
	for _, q := range in.decisions {
		escalated := firstEvent(q.events, string(decisions.Escalated), "")
		if escalated.IsZero() || !escalated.Before(in.end) {
			continue
		}
		chosen := firstEvent(q.events, string(decisions.Escalated), decisions.MaintainerChoiceCause)
		row := escalationRow{
			evidence: q.evidence,
			category: string(q.view.Escalation),
			// Older choices have no event to date the end of the wait.
			hasWait: q.view.Choice == "" || !chosen.IsZero(),
		}
		if row.hasWait {
			row.wait = waitUntil(escalated, chosen, in.end)
		}
		s.rows = append(s.rows, row)
	}
	slices.SortStableFunc(s.rows, func(a, b escalationRow) int { return cmp.Compare(a.category, b.category) })
}

func (s *escalationSection) render(table summary) {
	for _, escalation := range s.rows {
		table.row(escalation.item).escalations++
	}
}

func firstEvent(events []controlplane.Event, to, cause string) time.Time {
	for _, event := range events {
		if event.To == to && (cause == "" || event.Cause == cause) {
			return event.RecordedAt
		}
	}
	return time.Time{}
}

func waitUntil(start, stop, end time.Time) time.Duration {
	if stop.IsZero() || stop.After(end) {
		stop = end
	}
	return max(0, stop.Sub(start))
}

type decisionRow struct {
	evidence
	kind, rule          string
	answer, choice      string
	answeredBy          string
	defaultedAtDeadline bool
}

type decisionSection struct {
	rows []decisionRow
}

func (s *decisionSection) collect(in inputs) {
	for _, q := range in.decisions {
		v := q.view
		row := decisionRow{
			evidence:            q.evidence,
			kind:                v.Kind,
			rule:                v.Rule,
			answer:              v.Answer,
			choice:              v.Choice,
			defaultedAtDeadline: v.DefaultedAtDeadline(),
		}
		switch {
		case v.AnsweredBy == "maintainer" || (v.Escalated() && v.Choice != ""):
			row.answeredBy = "maintainer"
		case v.AnsweredBy == "default":
			row.answeredBy = "default"
		case v.AnsweredBy != "":
			row.answeredBy = "batch"
		}
		s.rows = append(s.rows, row)
	}
	slices.SortStableFunc(s.rows, func(a, b decisionRow) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.rule, b.rule))
	})
}

func (s *decisionSection) render(table summary) {
	for _, decision := range s.rows {
		row := table.row(decision.item)
		if answer := cmp.Or(decision.choice, decision.answer); answer != "" {
			row.answers[answer]++
		}
	}
}

type itemSpend struct {
	item
	attemptIDs []string
	dollars    float64
	cap        float64
	hasCap     bool
}

type spendSection struct {
	byRole    map[string]float64
	byItem    map[int]*itemSpend
	uncharged map[item]float64
}

// Deliberate duplication: budget.itemSpends in controlplane/budget/budget.go
// totals charged shares across all attempts for cap enforcement. Washup totals
// shares within the window and also groups spend by role. Share the sum if
// budget adds an attempt inclusion rule or a third per-item total needs it.
func (s *spendSection) collect(in inputs) {
	s.byRole = make(map[string]float64)
	s.byItem = make(map[int]*itemSpend)
	s.uncharged = make(map[item]float64)
	for _, attempt := range in.attempts {
		for _, view := range attempt.record.SpendRecords() {
			dollars, _ := measures.Spend(view.Measure(), nil)
			s.byRole[view.Role] += dollars
			if len(view.Charged) == 0 {
				s.uncharged[attempt.item] += dollars
			}
			share := budget.ChargedShare(view)
			for _, number := range view.Charged {
				tally := s.byItem[number]
				if tally == nil {
					tally = &itemSpend{item: in.item(number)}
					if in.cap != nil {
						tally.cap, tally.hasCap = in.cap(number)
					}
					s.byItem[number] = tally
				}
				tally.dollars += share
				tally.attemptIDs = append(tally.attemptIDs, view.ID)
			}
		}
	}
}

func (s *spendSection) render(table summary) {
	for _, spend := range s.byItem {
		table.row(spend.item).spend = spend
	}
	for item, dollars := range s.uncharged {
		table.row(item).uncharged = dollars
	}
}

type waitRow struct {
	evidence
	state    string
	duration time.Duration
}

type waitSection struct {
	escalations *escalationSection
	rows        []waitRow
}

func (s *waitSection) collect(in inputs) {
	for _, decision := range in.decisions {
		asked := decision.view.AskedAt
		if asked.IsZero() || !asked.Before(in.end) {
			continue
		}
		answered := firstEvent(decision.events, "answering", "")
		s.rows = append(s.rows, waitRow{
			evidence: decision.evidence,
			state:    "decision",
			duration: waitUntil(asked, answered, in.end),
		})
	}
	for _, escalation := range s.escalations.rows {
		if escalation.hasWait {
			s.rows = append(s.rows, waitRow{evidence: escalation.evidence, state: "maintainer", duration: escalation.wait})
		}
	}
}

func (s *waitSection) render(table summary) {
	for _, wait := range s.rows {
		row := table.row(wait.item)
		row.longest = max(row.longest, wait.duration)
	}
}
