package spread

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/gitdiff"
)

const maxEvidenceLines = 20

type PathEvidence struct {
	Path             string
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
func excerpt(h gitdiff.Hunk) (lines []string, total int) {
	var before, after []string
	for _, line := range h.Lines {
		switch line[0] {
		case '-':
			before = append(before, line)
		case '+':
			after = append(after, line)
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
				OmittedPaths: len(evidencePaths(signal.Key, change)),
			})
			e.OmittedChanges--
		}
		// Share the JSON budget including delimiters. Charge each additional
		// field against it, so even escaping control characters cannot overflow.
		allowance := (evidenceBytes-1)/len(selected) - 1
		encoded, _ := json.Marshal(e)
		if len(encoded) > allowance {
			return nil, fmt.Errorf("window evidence identifiers exceed budget")
		}
		remaining := allowance - len(encoded)
		for i, index := range indices {
			change := w.Changes[index]
			paths := evidencePaths(signal.Key, change)
			paths = paths[:min(maxSites, len(paths))]
			patch, err := gitdiff.Patch(git, change.Parent, change.Commit)
			if err != nil {
				return nil, err
			}
			hunks := map[string]gitdiff.Hunk{}
			for h := range gitdiff.Hunks(patch) {
				path := h.New.Path
				if path == "" {
					path = h.Old.Path
				}
				if slices.Contains(paths, path) {
					if _, exists := hunks[path]; !exists {
						hunks[path] = h
					}
				}
			}
			for _, path := range paths {
				h, ok := hunks[path]
				lines, total := excerpt(h)
				p := PathEvidence{Path: path, OldLine: h.Old.Line, NewLine: h.New.Line, Unavailable: !ok, OmittedLines: total}
				encoded, _ := json.Marshal(p)
				if len(encoded)+1 > remaining {
					break
				}
				remaining -= len(encoded) + 1
				for _, line := range lines {
					encoded, _ := json.Marshal(line)
					if len(encoded)+1 > remaining {
						break
					}
					remaining -= len(encoded) + 1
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
