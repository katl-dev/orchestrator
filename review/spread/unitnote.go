package spread

import (
	"cmp"
	"path"
	"slices"
)

const (
	unitNoteRows  = 5
	unitNoteBytes = 4 * 1024

	// MaxEvidenceBytes is the shared ceiling for spread evidence in a brief.
	MaxEvidenceBytes = evidenceBytes
)

// UnitNote tells a reviewer already judging a head that it adds code files to
// units qualifying in the window at End. Its rows are context, not candidates.
type UnitNote struct {
	End         string
	Rows        []UnitRow
	OmittedRows int
}

type UnitRow struct {
	Unit, Companion           string
	Measure                   Measure
	Count, Denominator        int
	OtherDenominator          int
	Threshold, CountThreshold int
	Issue                     int
	NewPaths                  []string
	OmittedPaths              int
}

// NewUnitNote matches the head's new code files to units by directory. Moved
// files and split parts are not new. The encoded note shares the brief's
// evidence budget with rendered evidence and its own note wrapper.
func NewUnitNote(end string, units []Signal, head Head, issue func(Key) int, rendered, wrapper int) (UnitNote, bool) {
	allowance := min(unitNoteBytes, MaxEvidenceBytes-rendered) - wrapper
	if allowance <= 0 {
		return UnitNote{}, false
	}
	created := map[string][]string{}
	for _, p := range head.Paths {
		if p.Class == Code && slices.Contains(head.Structure.Creations, p.Path) {
			created[path.Dir(p.Path)] = append(created[path.Dir(p.Path)], p.Path)
		}
	}
	type match struct {
		unit  string // the matched directory, which can be a pair's second
		row   UnitRow
		paths []string
	}
	var matches []match
	for _, s := range units {
		m := match{row: UnitRow{
			Unit:             s.Key.Path,
			Companion:        s.Key.Companion,
			Measure:          s.Key.Measure,
			Count:            s.Count,
			Denominator:      s.Denominator,
			OtherDenominator: s.OtherDenominator,
			Threshold:        s.Threshold,
			CountThreshold:   s.CountThreshold,
			Issue:            issue(s.Key),
		}}
		for _, name := range s.Key.Names(end) {
			if files := created[name.Path]; name.Unit && name.State == Live && len(files) > 0 {
				if m.paths == nil {
					m.unit = name.Path
				}
				m.paths = append(m.paths, files...)
			}
		}
		if m.paths != nil {
			m.row.OmittedPaths = len(m.paths)
			matches = append(matches, m)
		}
	}
	slices.SortFunc(matches, func(a, b match) int {
		return cmp.Or(cmp.Compare(a.unit, b.unit), cmp.Compare(a.row.Measure, b.row.Measure),
			cmp.Compare(a.row.Unit, b.row.Unit), cmp.Compare(a.row.Companion, b.row.Companion))
	})
	note := UnitNote{End: end, OmittedRows: len(matches)}
	budget := newElementBudget(allowance, note)
	var paths [][]string
	for _, m := range matches[:min(unitNoteRows, len(matches))] {
		if budget.admit(m.row) {
			note.Rows = append(note.Rows, m.row)
			note.OmittedRows--
			paths = append(paths, m.paths)
		}
	}
	for i := range maxSites {
		for j := range note.Rows {
			if row := &note.Rows[j]; i < len(paths[j]) && budget.admit(paths[j][i]) {
				row.NewPaths = append(row.NewPaths, paths[j][i])
				row.OmittedPaths--
			}
		}
	}
	return note, len(note.Rows) > 0
}
