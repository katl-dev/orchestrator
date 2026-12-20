package spread

import (
	"fmt"
	"slices"
)

const maxEvidenceLines = 20

type PathEvidence struct {
	Path             string
	Class            Class `json:",omitempty"`
	OldLine, NewLine int
	Lines            []string
	OmittedLines     int
	Unavailable      bool
}

type ChangeEvidence struct {
	Commit       string
	PR           int
	Paths        []PathEvidence
	OmittedPaths int
}

type WindowEvidence struct {
	Number                                        int
	Count, Denominator, Threshold, CountThreshold int
	Cost                                          CostComparison
	Changes                                       []ChangeEvidence
	OmittedChanges                                int
}

// excerpt takes leading lines from both sides when they exist. A long
// deletion run must not consume all the room for the replacement.
func excerpt(h *residualHunk) (lines []string, total int) {
	if h == nil {
		return nil, 0
	}
	var before, after []string
	for _, line := range h.lines {
		if line.removed {
			continue
		}
		switch line.side {
		case '-':
			before = append(before, "-"+line.text)
		case '+':
			after = append(after, "+"+line.text)
		}
	}
	oldCount := min(len(before), max(maxEvidenceLines/2, maxEvidenceLines-len(after)))
	newCount := min(len(after), maxEvidenceLines-oldCount)
	return append(slices.Clone(before[:oldCount]), after[:newCount]...), len(before) + len(after)
}

// Evidence rebuilds excerpts for the selected signals from their pinned trees.
// Counts and recent commit identifiers take precedence over excerpts. No patch
// is persisted. Paths without text are explicitly marked unavailable.
func (w Window) Evidence(git func(...string) ([]byte, error), selected []Signal) ([]WindowEvidence, error) {
	if len(selected) > maxCandidates {
		return nil, fmt.Errorf("too many window evidence candidates: %d", len(selected))
	}
	var evidence []WindowEvidence
	for i, signal := range selected {
		e := WindowEvidence{
			Number: i + 1, Count: signal.Count, Denominator: signal.Denominator,
			Threshold: signal.Threshold, CountThreshold: signal.CountThreshold,
			Cost: w.CompareCost(signal), OmittedChanges: len(signal.Support),
		}
		indices := slices.Clone(signal.Support)
		slices.Sort(indices)
		slices.Reverse(indices)
		indices = indices[:min(maxSites, len(indices))]
		for _, index := range indices {
			change := w.Changes[index]
			e.Changes = append(e.Changes, ChangeEvidence{
				Commit: change.Commit, PR: change.PR,
				OmittedPaths: len(w.evidencePaths(signal.Key, index)),
			})
			e.OmittedChanges--
		}
		allowance := evidenceAllowance(len(selected))
		budget := newElementBudget(allowance, e)
		if budget.overdrawn() {
			return nil, fmt.Errorf("window evidence identifiers exceed budget")
		}
		for i, index := range indices {
			change := w.Changes[index]
			paths := w.evidencePaths(signal.Key, index)
			paths = paths[:min(maxSites, len(paths))]
			classes := map[string]Class{}
			for _, p := range change.Paths {
				classes[p.Path] = p.Class
			}
			facts, err := readTreeChange(git, change.Parent, change.Commit, func(p string) Class { return classes[p] })
			if err != nil {
				return nil, err
			}
			hunks := map[string]*residualHunk{}
			for _, h := range facts.hunks {
				path := h.path()
				if slices.Contains(paths, path) && slices.ContainsFunc(h.lines, func(l *changedLine) bool { return !l.removed }) {
					if _, exists := hunks[path]; !exists {
						hunks[path] = h
					}
				}
			}
			for _, path := range paths {
				h, ok := hunks[path]
				lines, total := excerpt(h)
				p := PathEvidence{Path: path, Class: classes[path], Unavailable: !ok, OmittedLines: total}
				if ok {
					p.OldLine, p.NewLine = h.Old.Line, h.New.Line
				}
				if !budget.admit(p) {
					break
				}
				for _, line := range lines {
					if !budget.admit(line) {
						break
					}
					p.Lines = append(p.Lines, line)
					p.OmittedLines--
				}
				e.Changes[i].Paths = append(e.Changes[i].Paths, p)
				e.Changes[i].OmittedPaths--
			}
		}
		evidence = append(evidence, e)
	}
	return evidence, nil
}
