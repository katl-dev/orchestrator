package window

import (
	"github.com/katl-dev/orchestrator/review/spread"
)

// Measurement is one qualifying row of a window.
type Measurement struct {
	ID           string
	Signal       spread.Signal
	Support      int
	Cost         spread.CostComparison
	GroupSupport *[3]int `json:",omitempty"`
}

func measurementRow(w spread.Window, signal spread.Signal) Measurement {
	row := Measurement{ID: ID(signal.Key), Support: len(signal.Support), Cost: w.CompareCost(signal)}
	if signal.Groups != nil {
		counts := signal.Groups.SupportCounts()
		row.GroupSupport = &counts
	}
	signal.Support, signal.Groups = nil, nil
	row.Signal = signal
	return row
}

// Omissions counts what the evidence of a review left out.
type Omissions struct {
	Members, Changes, Paths, Hunks, Lines, Unavailable int
}

func omissions(excerpts []spread.WindowEvidence) Omissions {
	var o Omissions
	for _, e := range excerpts {
		o.Members += e.OmittedMembers
		if e.Groups != nil {
			o.Members += e.Groups.First.OmittedMembers + e.Groups.Second.OmittedMembers
		}
		o.Changes += e.OmittedChanges
		for _, ch := range e.Changes {
			o.Paths += ch.OmittedPaths
			for _, p := range ch.Paths {
				o.Hunks += p.OmittedHunks
				o.Lines += p.OmittedLines
				if p.LastHunk != nil {
					o.Lines += p.LastHunk.OmittedLines
				}
				if p.Unavailable {
					o.Unavailable++
				}
			}
		}
	}
	return o
}
