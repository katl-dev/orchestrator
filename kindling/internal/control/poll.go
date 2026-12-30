package control

import (
	"log/slog"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
)

// pollResults is what the last resync found. It has no lock: Kindling.mu guards
// it. The maps and the graph are replaced, never edited, so a reader may keep
// one after releasing mu.
type pollResults struct {
	selected  map[int]bool   // nil until the first successful resync
	epicOf    map[int]int    // an issue to its nearest open epic ancestor
	waitGraph *backlog.Graph // the last complete wait graph
	epics     []intake.EpicState
	reports   []intake.Report
	// epicsRead is true once the open epics have been read since startup.
	// Before then, empty epics means unknown.
	epicsRead bool
}

// admits reports whether issue n may still be worked, which every issue may
// until a resync has chosen the selection.
func (p *pollResults) admits(n int) bool { return p.selected == nil || p.selected[n] }

// publish records a resync's selection. A nil graph is an incomplete poll,
// which keeps the last complete one.
func (p *pollResults) publish(selected map[int]bool, epicOf map[int]int, graph *backlog.Graph) {
	p.selected, p.epicOf = selected, epicOf
	if graph != nil {
		p.waitGraph = graph
	}
}

// keepEpics records the open epics and warns of each problem not already held.
func (p *pollResults) keepEpics(log *slog.Logger, epics []intake.EpicState, reports []intake.Report) {
	for _, r := range reports {
		if !slices.Contains(p.reports, r) {
			log.Warn("epic problem", "issue", r.Issue, "problem", r.Problem)
		}
	}
	p.epics, p.reports = epics, reports
	p.epicsRead = true
}

func (p *pollResults) openEpics() ([]intake.EpicState, bool) {
	return slices.Clone(p.epics), p.epicsRead
}
