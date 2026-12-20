package spread

import (
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/gitdiff"
)

// Class is a mutually exclusive path class.
type Class string

const (
	Other Class = "other"
	Code  Class = "code"
	Tests Class = "tests"
	Docs  Class = "documentation"
)

// Classify resolves overlapping membership in the configured path groups.
func Classify(code, tests, docs bool) Class {
	switch {
	case tests:
		return Tests
	case docs:
		return Docs
	case code:
		return Code
	default:
		return Other
	}
}

type ChangedPath struct {
	Path  string
	Class Class
}

// ChangedPaths reads the distinct paths between two pinned trees. It includes
// paths without text evidence, and both sides of renames.
func ChangedPaths(git func(...string) ([]byte, error), from, to string, classify func(string) Class) ([]ChangedPath, error) {
	paths, err := gitdiff.Paths(git, from, to)
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	changed := make([]ChangedPath, 0, len(paths))
	for _, path := range paths {
		changed = append(changed, ChangedPath{Path: path, Class: classify(path)})
	}
	return changed, nil
}

// Move records a one-to-one rename, including its direct parent directories.
type Move struct {
	From, To       string
	FromDir, ToDir string
	Edited         bool
}

// Split retires a source even when the source path remains. Destinations are
// new files, and their directories are possible extraction sites.
type Split struct {
	Source, SourceDir            string
	Retained                     bool
	Destinations, ExtractionDirs []string
}

// DirectoryMove records a whole direct-file inventory transferred by renames.
type DirectoryMove struct{ From, To string }

// NameEdit counts structural replacement lines at a path. A path can also
// contain remaining edits.
type NameEdit struct {
	Path  string
	Lines int
}

// Structure keeps movement separate from the paths contributing to spread.
type Structure struct {
	Moves       []Move
	Splits      []Split
	Directories []DirectoryMove
	NameEdits   []NameEdit
	// Creations and Deletions exclude attributed moves and split parts.
	Creations, Deletions []string
	// EmptiedDirectories had direct code files before the step and none after.
	EmptiedDirectories []string
	// PossibleExtractionDirs includes the directories of ordinary new code
	// files and code files with remaining deletions, even without a block match.
	PossibleExtractionDirs []string
}

// treeChange is the shared pinned-tree classification used by both readers.
type treeChange struct {
	paths, remaining []ChangedPath
	structure        Structure
	hunks            []*residualHunk
}

// residualHunk keeps the original pairing and coordinates when lines are
// removed from spread. Its lines retain their original order and numbers.
type residualHunk struct {
	gitdiff.Hunk
	lines    []*changedLine
	old, new map[int]*changedLine
}

type changedLine struct {
	text                         string
	side                         byte
	removed, noNewline, runStart bool
}

func newResidualHunk(h gitdiff.Hunk) *residualHunk {
	r := &residualHunk{Hunk: h, old: map[int]*changedLine{}, new: map[int]*changedLine{}}
	old, next := h.Old.Line, h.New.Line
	start := true
	var last *changedLine
	for _, line := range h.Lines {
		switch line[0] {
		case '-', '+':
			l := &changedLine{text: line[1:], side: line[0], runStart: start}
			start = false
			last = l
			r.lines = append(r.lines, l)
			if l.side == '-' {
				r.old[old] = l
				old++
			} else {
				r.new[next] = l
				next++
			}
		case ' ':
			start = true
			last = nil
			old++
			next++
		case '\\':
			if last != nil {
				last.noNewline = true
			}
		}
	}
	return r
}

func (h *residualHunk) path() string {
	if h.New.Path != "" {
		return h.New.Path
	}
	return h.Old.Path
}

func readTreeChange(git func(...string) ([]byte, error), from, to string, classify func(string) Class) (treeChange, error) {
	changes, err := gitdiff.Changes(git, from, to)
	if err != nil {
		return treeChange{}, err
	}
	slices.SortFunc(changes, func(a, b gitdiff.Change) int { return strings.Compare(a.Path, b.Path) })
	result := treeChange{paths: []ChangedPath{}, remaining: []ChangedPath{}}
	if len(changes) == 0 {
		return result, nil
	}
	byPath := map[string]gitdiff.Change{}
	for _, c := range changes {
		byPath[c.Path] = c
		result.paths = append(result.paths, ChangedPath{c.Path, classify(c.Path)})
	}
	moves, excluded := exactMoves(changes)
	patch, err := gitdiff.Patch(git, from, to)
	if err != nil {
		return treeChange{}, err
	}
	var hunks []*residualHunk
	for h := range gitdiff.Hunks(patch) {
		hunks = append(hunks, newResidualHunk(h))
	}
	edited, splits := blockMoves(byPath, hunks, excluded)
	moves = append(moves, edited...)
	slices.SortFunc(moves, func(a, b Move) int { return strings.Compare(a.From, b.From) })
	result.structure.Moves, result.structure.Splits = moves, splits
	moved := map[string]bool{}
	for _, m := range moves {
		moved[m.From], moved[m.To] = true, true
	}
	for _, h := range hunks {
		if !moved[h.path()] {
			result.hunks = append(result.hunks, h)
		}
	}
	for _, m := range edited {
		patch, err := gitdiff.BlobPatch(git, byPath[m.From].OldBlob, byPath[m.To].NewBlob)
		if err != nil {
			return treeChange{}, err
		}
		for h := range gitdiff.Hunks(patch) {
			h.Old.Path, h.New.Path = m.From, m.To
			result.hunks = append(result.hunks, newResidualHunk(h))
		}
	}
	if slices.ContainsFunc(changes, func(c gitdiff.Change) bool { return c.Status == "D" }) {
		before, err := gitdiff.Inventory(git, from)
		if err != nil {
			return treeChange{}, err
		}
		after, err := gitdiff.Inventory(git, to)
		if err != nil {
			return treeChange{}, err
		}
		result.structure.Directories = directoryMoves(moves, before, after)
		isCode := func(p string) bool { return classify(p) == Code }
		for _, dir := range slices.Sorted(maps.Keys(before)) {
			if slices.ContainsFunc(before[dir], isCode) && !slices.ContainsFunc(after[dir], isCode) {
				result.structure.EmptiedDirectories = append(result.structure.EmptiedDirectories, dir)
			}
		}
		result.structure.NameEdits = filterNameEdits(result.hunks, moves, result.structure.Directories)
	}
	// A path with no text evidence still counts unless it was an exact move.
	// A mode change survives even when every text line was structural.
	text, remaining := map[string]bool{}, map[string]bool{}
	for _, h := range result.hunks {
		text[h.path()] = true
		if slices.ContainsFunc(h.lines, func(l *changedLine) bool { return !l.removed }) {
			remaining[h.path()] = true
		}
	}
	for _, m := range moves {
		if m.Edited && !text[m.To] {
			remaining[m.To] = true
		}
	}
	splitSources, splitDestinations := map[string]bool{}, map[string]bool{}
	for _, s := range splits {
		splitSources[s.Source] = true
		for _, dest := range s.Destinations {
			splitDestinations[dest] = true
		}
	}
	for _, c := range changes {
		if !moved[c.Path] {
			if !text[c.Path] || c.Status != "A" && c.Status != "D" && c.OldMode != c.NewMode {
				remaining[c.Path] = true
			}
			if c.Status == "D" && !splitSources[c.Path] {
				result.structure.Deletions = append(result.structure.Deletions, c.Path)
			}
			if c.Status == "A" && !splitDestinations[c.Path] {
				result.structure.Creations = append(result.structure.Creations, c.Path)
			}
		}
		if remaining[c.Path] {
			result.remaining = append(result.remaining, ChangedPath{c.Path, classify(c.Path)})
		}
	}
	result.structure.PossibleExtractionDirs = extractionDirs(result.structure.Creations, result.hunks, classify)
	return result, nil
}

func extractionDirs(creations []string, hunks []*residualHunk, classify func(string) Class) []string {
	newDirs := map[string]bool{}
	for _, p := range creations {
		if classify(p) == Code {
			newDirs[path.Dir(p)] = true
		}
	}
	if len(newDirs) == 0 {
		return nil
	}
	sourceDirs := map[string]bool{}
	for _, h := range hunks {
		if h.Old.Path == "" || classify(h.Old.Path) != Code {
			continue
		}
		if slices.ContainsFunc(h.lines, func(l *changedLine) bool {
			return l.side == '-' && !l.removed && strings.TrimSpace(l.text) != ""
		}) {
			sourceDirs[path.Dir(h.Old.Path)] = true
		}
	}
	if len(sourceDirs) == 0 {
		return nil
	}
	maps.Copy(sourceDirs, newDirs)
	return slices.Sorted(maps.Keys(sourceDirs))
}

func newMove(from, to string, edited bool) Move {
	return Move{From: from, To: to, FromDir: path.Dir(from), ToDir: path.Dir(to), Edited: edited}
}

func exactMoves(changes []gitdiff.Change) ([]Move, map[string]bool) {
	type blobIdentity struct{ mode, blob string }
	deleted, added := map[blobIdentity][]string{}, map[blobIdentity][]string{}
	for _, c := range changes {
		switch c.Status {
		case "D":
			if c.OldMode != "160000" {
				key := blobIdentity{c.OldMode, c.OldBlob}
				deleted[key] = append(deleted[key], c.Path)
			}
		case "A":
			if c.NewMode != "160000" {
				key := blobIdentity{c.NewMode, c.NewBlob}
				added[key] = append(added[key], c.Path)
			}
		}
	}
	var moves []Move
	excluded := map[string]bool{}
	for key, sources := range deleted {
		destinations := added[key]
		if len(destinations) == 0 {
			continue
		}
		for _, p := range sources {
			excluded[p] = true
		}
		for _, p := range destinations {
			excluded[p] = true
		}
		if len(sources) == 1 && len(destinations) == 1 {
			moves = append(moves, newMove(sources[0], destinations[0], false))
		}
	}
	return moves, excluded
}

func directoryMoves(moves []Move, before, after map[string][]string) []DirectoryMove {
	bySource := map[string][]Move{}
	for _, m := range moves {
		bySource[m.FromDir] = append(bySource[m.FromDir], m)
	}
	var dirs []DirectoryMove
	for source, group := range bySource {
		dest := group[0].ToDir
		if source == "." || dest == "." || source == dest ||
			len(before[source]) != len(group) || len(after[source]) != 0 ||
			len(before[dest]) != 0 || len(after[dest]) != len(group) {
			continue
		}
		if slices.ContainsFunc(group, func(m Move) bool { return m.ToDir != dest }) {
			continue
		}
		dirs = append(dirs, DirectoryMove{source, dest})
	}
	slices.SortFunc(dirs, func(a, b DirectoryMove) int { return strings.Compare(a.From, b.From) })
	return dirs
}

func filterNameEdits(hunks []*residualHunk, moves []Move, dirs []DirectoryMove) []NameEdit {
	names := map[string]string{}
	for _, m := range moves {
		names[m.From] = m.To
	}
	for _, d := range dirs {
		names[d.From] = d.To
	}
	counts := map[string]int{}
	for _, h := range hunks {
		for site := range pairedLines(h.Hunk) {
			old, next := h.old[site.OldLine], h.new[site.NewLine]
			if old.removed || next.removed || old.noNewline != next.noNewline {
				continue
			}
			if followsName(site.Before, site.After, names) {
				old.removed, next.removed = true, true
				counts[h.path()]++
			}
		}
	}
	var edits []NameEdit
	for p, n := range counts {
		edits = append(edits, NameEdit{p, n})
	}
	slices.SortFunc(edits, func(a, b NameEdit) int { return strings.Compare(a.Path, b.Path) })
	return edits
}

func followsName(before, after string, names map[string]string) bool {
	for old, next := range names {
		if old == next || len(before)-len(old)+len(next) != len(after) {
			continue
		}
		for offset := 0; offset < len(before); {
			i := strings.Index(before[offset:], old)
			if i < 0 {
				break
			}
			i += offset
			end := i + len(old)
			if nameBoundary(before, i, true) && nameBoundary(before, end, false) &&
				before[:i] == after[:i] && after[i:i+len(next)] == next && before[end:] == after[i+len(next):] {
				return true
			}
			offset = i + 1
		}
	}
	return false
}

func nameBoundary(line string, at int, left bool) bool {
	if at == 0 || at == len(line) {
		return true
	}
	var r rune
	if left {
		r, _ = utf8.DecodeLastRuneInString(line[:at])
	} else {
		r, _ = utf8.DecodeRuneInString(line[at:])
	}
	return unicode.IsSpace(r) || r == '"' || r == '\'' || r == '`' || r == '/'
}
