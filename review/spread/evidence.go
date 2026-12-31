package spread

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"

	"github.com/katl-dev/orchestrator/roles"
)

const maxEvidenceLines = 20

const (
	firstSide  = roles.SpreadFirstSide
	secondSide = roles.SpreadSecondSide
	bothSides  = "both"
)

type HunkEvidence struct {
	OldLine, NewLine int
	Lines            []string
	OmittedLines     int
}

type PathEvidence struct {
	ID, Path          string
	Class             Class  `json:",omitempty"`
	Side              string `json:",omitempty"`
	WindowFile        string `json:",omitempty"`
	WindowFileHistory string `json:",omitempty"`
	Unavailable       bool
	AuthorLine        int `json:",omitempty"`
	AuthorChoice      string
	LastHunk          *HunkEvidence `json:",omitempty"`
	OmittedHunks      int           `json:",omitempty"`
	HunkEvidence
}

func (p PathEvidence) Citation(commit string) roles.SpreadEvidenceSite {
	file := p.WindowFile
	if file == "" {
		file = p.Path
	}
	if p.WindowFileHistory != "" {
		// A retired name and a later reuse of its spelling are different files.
		file += "\x00" + p.WindowFileHistory
	}
	return roles.SpreadEvidenceSite{Commit: commit, Path: p.Path, File: file, Side: p.Side}
}

type ChangeEvidence struct {
	ID, Commit   string
	PR           int
	Side         string `json:",omitempty"`
	Paths        []PathEvidence
	OmittedPaths int
}

type GroupEvidence struct {
	Count, OmittedMembers int
	Members               []string
}

type GroupEvidencePair struct {
	First, Second GroupEvidence
	Overlap       int
	Threshold     int
}

type GainMember struct {
	Path  string
	Count int
}

type WindowEvidence struct {
	Number                                        int
	Count, Denominator, Threshold, CountThreshold int
	OtherDenominator                              int `json:",omitempty"`
	Cost                                          CostComparison
	Groups                                        *GroupEvidencePair `json:",omitempty"`
	GainMembers                                   []GainMember       `json:",omitempty"`
	OmittedMembers                                int                `json:",omitempty"`
	Changes                                       []ChangeEvidence
	OmittedChanges                                int
}

// excerpt balances deletions and additions and keeps the cited addition in
// view when the hunk is longer than the available lines.
func excerpt(h *residualHunk, limit, authorLine int) excerptText {
	var before, after []string
	anchor := 0
	for _, line := range h.lines {
		if line.removed {
			continue
		}
		switch line.side {
		case '-':
			before = append(before, "-"+line.text)
		case '+':
			if line == h.new[authorLine] {
				anchor = len(after)
			}
			after = append(after, "+"+line.text)
		}
	}
	oldCount := min(len(before), max(limit/2, limit-len(after)))
	newCount := min(len(after), limit-oldCount)
	start := min(max(0, anchor-newCount/2), len(after)-newCount)
	lines := append(slices.Clone(before[:oldCount]), after[start:start+newCount]...)
	priority := -1
	if newCount > 0 {
		priority = oldCount + anchor - start
	}
	return excerptText{
		hunk:     HunkEvidence{OldLine: h.Old.Line, NewLine: h.New.Line, OmittedLines: len(before) + len(after)},
		lines:    lines,
		priority: priority,
	}
}

type pathExample struct {
	path, side string
	file       Name
	class      Class
	hunks      []*residualHunk
	author     CheckedSite
	choice     string
	gains      int
}

func (w Window) examplePaths(signal Signal, index int, facts treeChange) []pathExample {
	change := w.Changes[index]
	gain := signal.Key.Measure == GainSet
	members := signal.Key.memberNames(w.End)
	examples := map[string]*pathExample{}
	var paths []*pathExample
	for _, path := range w.evidencePaths(signal.Key, index) {
		file := w.fileAt(index, path)
		p := &pathExample{path: path, file: file.name}
		switch signal.Key.Measure {
		case GainSet:
			if !slices.Contains(change.Gains, path) {
				continue
			}
			p.side = "gain"
			if i := slices.Index(members, file.name); i >= 0 && i < len(signal.MemberGains) {
				p.gains = signal.MemberGains[i]
			}
		case SeparateGroups:
			if signal.Groups == nil {
				continue
			}
			switch {
			case slices.Contains(signal.Groups.First.Members, file.name):
				p.side = firstSide
			case slices.Contains(signal.Groups.Second.Members, file.name):
				p.side = secondSide
			default:
				continue
			}
		case CoupledUnits:
			unit := w.unitName(path, file.revision)
			p.side = firstSide
			if unit == keyName(signal.Key.Companion, signal.Key.CompanionHistory, w.End, true) {
				p.side = secondSide
			}
		case UnitGrowth:
			if !slices.Contains(change.Structure.Creations, path) {
				continue
			}
			p.side = "creation"
		case UnitShare:
			p.side = "unit"
		}
		examples[path] = p
		paths = append(paths, p)
	}
	for _, path := range change.Paths {
		if p := examples[path.Path]; p != nil {
			p.class = path.Class
		}
	}
	for _, h := range facts.hunks {
		p := examples[h.path()]
		if p == nil {
			continue
		}
		if slices.ContainsFunc(h.lines, func(l *changedLine) bool { return !l.removed }) {
			p.hunks = append(p.hunks, h)
		}
	}
	for _, decision := range change.Decisions {
		for _, site := range decision.Sites {
			p := examples[site.Path]
			if p == nil || p.author.Line != 0 {
				continue
			}
			if slices.ContainsFunc(p.hunks, func(h *residualHunk) bool { return matchesAuthorSite(h, site) }) {
				p.author, p.choice = site, decision.Decision
			}
		}
	}
	if gain {
		slices.SortStableFunc(paths, func(a, b *pathExample) int {
			switch {
			case a.author.Line > 0 && b.author.Line == 0:
				return -1
			case b.author.Line > 0 && a.author.Line == 0:
				return 1
			default:
				return cmp.Compare(a.gains, b.gains)
			}
		})
	}
	if signal.Key.Measure == CoupledUnits || signal.Key.Measure == SeparateGroups {
		// Reserve a path from each represented side before taking other paths.
		for i, p := range paths {
			if p.side != paths[0].side {
				copy(paths[2:i+1], paths[1:i])
				paths[1] = p
				break
			}
		}
	}
	var result []pathExample
	for _, p := range paths {
		result = append(result, *p)
	}
	return result
}

func matchesAuthorSite(h *residualHunk, site CheckedSite) bool {
	line := h.new[site.Line]
	return h.New.Path == site.Path && line != nil && !line.removed && site.Digest == digest(line.text)
}

func groupSide(groups *GroupPair, index int) string {
	first := slices.Contains(groups.First.Support, index)
	second := slices.Contains(groups.Second.Support, index)
	switch {
	case first && second:
		return bothSides
	case first:
		return firstSide
	case second:
		return secondSide
	}
	return ""
}

func exampleChanges(signal Signal) []int {
	recent := slices.Clone(signal.Support)
	slices.Sort(recent)
	slices.Reverse(recent)
	if signal.Groups == nil {
		return recent[:min(maxSites, len(recent))]
	}
	var selected []int
	for _, side := range []string{firstSide, secondSide} {
		if i := slices.IndexFunc(recent, func(index int) bool { return groupSide(signal.Groups, index) == side }); i >= 0 {
			selected = append(selected, recent[i])
		}
	}
	for _, index := range recent {
		if len(selected) == maxSites {
			break
		}
		if !slices.Contains(selected, index) {
			selected = append(selected, index)
		}
	}
	return selected
}

// preferDifferentFiles puts a previously unseen file first where possible.
func preferDifferentFiles(examples [][]pathExample) {
	seen := map[Name]bool{}
	for _, paths := range examples {
		i := slices.IndexFunc(paths, func(p pathExample) bool { return !seen[p.file] })
		if i >= 0 {
			paths[0], paths[i] = paths[i], paths[0]
			seen[paths[0].file] = true
		}
	}
	// If every later change touches only the newest change's first file,
	// take a different file from the newest change.
	if len(seen) == 1 {
		first := slices.IndexFunc(examples, func(paths []pathExample) bool { return len(paths) > 0 })
		if first >= 0 && len(examples[first]) > 1 &&
			slices.ContainsFunc(examples[first+1:], func(paths []pathExample) bool { return len(paths) > 0 }) {
			examples[first][0], examples[first][1] = examples[first][1], examples[first][0]
		}
	}
}

type excerptText struct {
	hunk     HunkEvidence
	lines    []string
	priority int
	admitted [maxEvidenceLines]bool
}

func (e *excerptText) admit(budget *elementBudget, line int) {
	if line >= 0 && line < len(e.lines) && !e.admitted[line] && budget.admit(e.lines[line]) {
		e.admitted[line] = true
	}
}

func (e excerptText) evidence() HunkEvidence {
	for i, line := range e.lines {
		if e.admitted[i] {
			e.hunk.Lines = append(e.hunk.Lines, line)
			e.hunk.OmittedLines--
		}
	}
	return e.hunk
}

func (p pathExample) evidence(gain bool) (PathEvidence, excerptText, excerptText) {
	totalHunks := len(p.hunks)
	if gain && p.author.Line == 0 {
		var gaining []*residualHunk
		for _, h := range p.hunks {
			if gainingHunk(h) {
				gaining = append(gaining, h)
			}
		}
		p.hunks = gaining
	}
	e := PathEvidence{
		Path:         p.path,
		Side:         p.side,
		Class:        p.class,
		Unavailable:  len(p.hunks) == 0,
		AuthorLine:   p.author.Line,
		OmittedHunks: totalHunks,
	}
	if p.file.Path != p.path {
		e.WindowFile = p.file.Path
	}
	e.WindowFileHistory = p.file.history()
	if e.Unavailable {
		return e, excerptText{}, excerptText{}
	}
	first := p.hunks[0]
	e.OmittedHunks--
	authorLine := 0
	if gain && p.author.Line != 0 {
		authorLine = p.author.Line
		for _, h := range p.hunks {
			if matchesAuthorSite(h, p.author) {
				first = h
				break
			}
		}
	}
	limit := maxEvidenceLines
	var last excerptText
	if gain && len(p.hunks) > 1 && authorLine == 0 {
		limit /= 2
		last = excerpt(p.hunks[len(p.hunks)-1], limit, 0)
		e.LastHunk = &last.hunk
		e.OmittedHunks--
	}
	leading := excerpt(first, limit, authorLine)
	e.HunkEvidence = leading.hunk
	return e, leading, last
}

// Evidence rebuilds examples from pinned trees. Budget commit and path
// identifiers before text so a long first hunk cannot hide another side.
func (w Window) Evidence(git func(...string) ([]byte, error), selected []Signal) ([]WindowEvidence, error) {
	if len(selected) > maxCandidates {
		return nil, fmt.Errorf("too many window evidence candidates: %d", len(selected))
	}
	var evidence []WindowEvidence
	for _, signal := range selected {
		e, err := w.signalEvidence(git, signal, len(evidence)+1, evidenceAllowance(len(selected)))
		if err != nil {
			return nil, err
		}
		evidence = append(evidence, e)
	}
	return evidence, nil
}

func (w Window) signalEvidence(git func(...string) ([]byte, error), signal Signal, number, allowance int) (WindowEvidence, error) {
	e := WindowEvidence{
		Number:           number,
		Count:            signal.Count,
		Denominator:      signal.Denominator,
		Threshold:        signal.Threshold,
		CountThreshold:   signal.CountThreshold,
		OtherDenominator: signal.OtherDenominator,
		Cost:             w.CompareCost(signal),
	}
	if g := signal.Groups; g != nil {
		e.Groups = &GroupEvidencePair{
			First:     GroupEvidence{Count: len(g.First.Support), OmittedMembers: len(g.First.Members)},
			Second:    GroupEvidence{Count: len(g.Second.Support), OmittedMembers: len(g.Second.Members)},
			Overlap:   len(g.Overlap),
			Threshold: signal.OverlapThreshold,
		}
	}
	members := signal.Key.memberNames(w.End)
	e.OmittedMembers = len(members)
	indices := exampleChanges(signal)
	e.OmittedChanges = len(signal.Support) - len(indices)
	examples := make([][]pathExample, len(indices))
	for i, index := range indices {
		change := w.Changes[index]
		classes := map[string]Class{}
		for _, p := range change.Paths {
			classes[p.Path] = p.Class
		}
		facts, err := readTreeChange(git, change.Parent, change.Commit, func(p string) Class { return classes[p] })
		if err != nil {
			return WindowEvidence{}, err
		}
		examples[i] = w.examplePaths(signal, index, facts)
		c := ChangeEvidence{ID: strconv.Itoa(i + 1), Commit: change.Commit, PR: change.PR, OmittedPaths: len(examples[i])}
		if signal.Groups != nil {
			c.Side = groupSide(signal.Groups, index)
		} else if signal.Key.Measure == CoupledUnits {
			c.Side = bothSides
		}
		e.Changes = append(e.Changes, c)
	}
	if signal.Key.Measure == UnitShare || signal.Key.Measure == UnitGrowth {
		preferDifferentFiles(examples)
	}
	budget := newElementBudget(allowance, e)
	if budget.overdrawn() {
		return WindowEvidence{}, fmt.Errorf("window evidence identifiers exceed budget")
	}
	gain := signal.Key.Measure == GainSet
	type pathExcerpts struct {
		change, path int
		first, last  excerptText
	}
	var excerpts []pathExcerpts
	// Take each change's first path before its second, and take both required
	// paths for a gain or coupling before the optional third and later paths.
	for j := range maxSites {
		for i, paths := range examples {
			if j >= len(paths) {
				continue
			}
			p, first, last := paths[j].evidence(gain)
			c := &e.Changes[i]
			p.ID = fmt.Sprintf("%s.%d", c.ID, len(c.Paths)+1)
			if !budget.admit(p) {
				continue
			}
			k := len(c.Paths)
			c.Paths = append(c.Paths, p)
			c.OmittedPaths--
			if !p.Unavailable {
				excerpts = append(excerpts, pathExcerpts{i, k, first, last})
			}
		}
	}
	for i, c := range e.Changes {
		for j := range c.Paths {
			p := &c.Paths[j]
			// Path metadata already includes the empty AuthorChoice field.
			if source := slices.IndexFunc(examples[i], func(x pathExample) bool { return x.path == p.Path }); source >= 0 {
				if choice := examples[i][source].choice; choice != "" && budget.admit(choice) {
					p.AuthorChoice = choice
				}
			}
		}
	}
	if g := signal.Groups; g != nil {
		for i := range max(len(g.First.Members), len(g.Second.Members)) {
			addGroupMember(&budget, &e.Groups.First, g.First.Members, i)
			addGroupMember(&budget, &e.Groups.Second, g.Second.Members, i)
		}
	}
	for i, member := range members {
		m := GainMember{Path: member.Path}
		if i < len(signal.MemberGains) {
			m.Count = signal.MemberGains[i]
		}
		if budget.admit(m) {
			e.GainMembers = append(e.GainMembers, m)
			e.OmittedMembers--
		}
	}
	// Reserve the cited addition, or the first addition from the last gaining
	// hunk, before surrounding lines compete for the remaining budget.
	for i := range excerpts {
		x := &excerpts[i]
		if gain && e.Changes[x.change].Paths[x.path].AuthorLine != 0 {
			x.first.admit(&budget, x.first.priority)
		}
		x.last.admit(&budget, x.last.priority)
	}
	// Give each hunk a chance to show its edits. An oversized line leaves
	// room for later lines.
	for line := range maxEvidenceLines {
		for i := range excerpts {
			x := &excerpts[i]
			x.last.admit(&budget, line)
			x.first.admit(&budget, line)
		}
	}
	for _, x := range excerpts {
		p := &e.Changes[x.change].Paths[x.path]
		p.HunkEvidence = x.first.evidence()
		if p.LastHunk != nil {
			*p.LastHunk = x.last.evidence()
		}
	}
	return e, nil
}

func addGroupMember(budget *elementBudget, group *GroupEvidence, members []Name, index int) {
	if index < len(members) && budget.admit(members[index].Path) {
		group.Members = append(group.Members, members[index].Path)
		group.OmittedMembers--
	}
}
