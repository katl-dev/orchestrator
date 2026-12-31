package spread

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/roles"
)

// Cost records coverage independently for each measure. RecordedDollars can
// include partial or estimated charges even when Dollars is unknown.
type Cost struct {
	Dollars         *float64
	RecordedDollars float64
	Attempts        *int
	FixRounds       *int
	InexactAttempts int
}

// Change is one first-parent step, in chronological order within a window.
type Change struct {
	Commit, Parent string
	PR             int
	// Paths retains the complete diff's path list, including movement.
	Paths          []ChangedPath
	RemainingPaths []ChangedPath
	Structure      Structure
	TestEdits      []string
	Gains          []string
	Decisions      []CheckedDecision // verified at Commit, used only as evidence
	// Endpoint inventories are populated on the first and last steps.
	CodeBefore, CodeAfter map[string][]string
	Cost                  Cost
}

// Movement is the structural work retained in window and correction summaries.
type Movement struct {
	Commit      string
	Moves       []Move
	Splits      []Split
	Directories []DirectoryMove `json:",omitempty"`
	NameEdits   []NameEdit
}

func (c Change) Movement() (Movement, bool) {
	m := c.Structure
	return Movement{
		Commit:      c.Commit,
		Moves:       m.Moves,
		Splits:      m.Splits,
		Directories: m.Directories,
		NameEdits:   m.NameEdits,
	}, len(m.Moves)+len(m.Splits)+len(m.Directories)+len(m.NameEdits) > 0
}

// A Change assembled without a tree read has only ordinary changed paths.
// A read with no remaining edits instead supplies a non-nil empty slice.
func (c Change) remainingPaths() []ChangedPath {
	if c.RemainingPaths == nil {
		return c.Paths
	}
	return c.RemainingPaths
}

// ReadWindow reads exactly size first-parent steps ending at a pinned commit.
// The root has no first parent and is not an observation. A short or shallow
// history cannot supply a full window.
func ReadWindow(git func(...string) ([]byte, error), end string, size int, classify func(string) Class) ([]Change, error) {
	if size < 1 {
		return nil, fmt.Errorf("invalid window size %d", size)
	}
	steps, err := gitdiff.FirstParents(git, end, size)
	if err != nil {
		return nil, err
	}
	var changes []Change
	for _, step := range steps {
		if step.Parent == "" {
			break
		}
		change := Change{Commit: step.Commit, Parent: step.Parent}
		facts, err := readTreeChange(git, change.Parent, change.Commit, classify)
		if err != nil {
			return nil, err
		}
		change.Paths, change.RemainingPaths, change.Structure = facts.paths, facts.remaining, facts.structure
		change.TestEdits = testEdits(facts.hunks, classify)
		change.Gains = gainingFiles(facts.hunks, classify)
		changes = append(changes, change)
	}
	if len(changes) != size {
		return nil, fmt.Errorf("%w at %s: %d of %d steps", gitdiff.ErrIncompleteHistory, end, len(changes), size)
	}
	slices.Reverse(changes)
	changes[0].CodeBefore, err = codeInventory(git, changes[0].Parent, classify)
	if err != nil {
		return nil, err
	}
	changes[len(changes)-1].CodeAfter, err = codeInventory(git, end, classify)
	if err != nil {
		return nil, err
	}
	return changes, nil
}

func codeInventory(git func(...string) ([]byte, error), tree string, classify func(string) Class) (map[string][]string, error) {
	dirs, err := gitdiff.Inventory(git, tree)
	if err != nil {
		return nil, err
	}
	for dir, files := range dirs {
		files = slices.DeleteFunc(files, func(p string) bool { return classify(p) != Code })
		if len(files) == 0 {
			delete(dirs, dir)
		} else {
			slices.Sort(files)
			dirs[dir] = files
		}
	}
	return dirs, nil
}

func nonblankEdits(h *residualHunk) (added, deleted int) {
	for _, line := range h.lines {
		if line.removed || strings.TrimSpace(line.text) == "" {
			continue
		}
		switch line.side {
		case '+':
			added++
		case '-':
			deleted++
		}
	}
	return added, deleted
}

func gainingHunk(h *residualHunk) bool {
	added, deleted := nonblankEdits(h)
	return added > deleted
}

func gainingFiles(hunks []*residualHunk, classify func(string) Class) []string {
	gains := map[string]bool{}
	for _, h := range hunks {
		class := classify(h.New.Path)
		if h.New.Path == "" || class != Code && class != Tests {
			continue
		}
		if gainingHunk(h) {
			gains[h.New.Path] = true
		}
	}
	return slices.Sorted(maps.Keys(gains))
}

// testEdits is a maintenance proxy only. It cannot count test declarations.
func testEdits(hunks []*residualHunk, classify func(string) Class) []string {
	type counts struct {
		deleted int
		grows   bool
	}
	edits := map[string]counts{}
	for _, h := range hunks {
		if h.Old.Path == "" || h.New.Path == "" || classify(h.New.Path) != Tests {
			continue
		}
		added, deleted := nonblankEdits(h)
		c := edits[h.New.Path]
		c.deleted += deleted
		c.grows = c.grows || added > deleted
		edits[h.New.Path] = c
	}
	var paths []string
	for path, c := range edits {
		if c.deleted > 0 && !c.grows {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

// Total is the distribution of all paths. Maintenance counts the test proxy.
const (
	Total       Class = "total"
	Maintenance Class = "test_edits"
)

type Distribution struct {
	Counts      []int // aligned with Changes, including zeroes
	Median, P90 int
}

func distribution(values []int) Distribution {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return Distribution{Counts: values, Median: sorted[(len(sorted)-1)/2], P90: sorted[len(sorted)-1-len(sorted)/10]}
}

type Measure = roles.SpreadMeasure

const (
	Wide            = roles.SpreadWide
	Hot             = roles.SpreadHot
	Together        = roles.SpreadTogether
	TestMaintenance = roles.SpreadTestMaintenance
	UnitShare       = roles.SpreadUnitShare
	UnitGrowth      = roles.SpreadUnitGrowth
	SeparateGroups  = roles.SpreadSeparateGroups
	CoupledUnits    = roles.SpreadCoupledUnits
	GainSet         = roles.SpreadGainSet
)

// Key distinguishes directional file pairs and canonical unordered unit pairs.
type Key struct {
	Measure         Measure
	Class           Class
	Path, Companion string
	// Active paths are relative to the pinned window end. History qualifies
	// a retired or unresolved name by its last known revision and state.
	PathHistory, CompanionHistory string `json:",omitempty"`
	Unit                          bool   `json:",omitempty"`
	Members                       string `json:",omitempty"`
}

type Signal struct {
	Key                       Key
	Count, Denominator        int
	Threshold, CountThreshold int
	Support                   []int // indices in chronological Changes
	OtherDenominator          int   // reciprocal unit coupling
	Groups                    *GroupPair
	OverlapThreshold          int
	MemberGains               []int // aligned with the key's sorted members
	Infrequent, MinMembers    int
}

type Window struct {
	End     string
	Changes []Change
	Files   map[Class]Distribution
	Signals []Signal
	// Historical observations retain their support but cannot be selected.
	Historical   []Signal
	settings     Settings
	support      map[Key][]int
	pairBase     map[Key]int
	observations []map[string]fileObservation
	translation  Translation
	scope        scopeMeasurements
}

type fileObservation struct {
	name     Name
	revision string // the original side of the step, for unit evidence
}

// MeasureWindow computes structural signals independent of cost coverage.
func MeasureWindow(changes []Change, settings Settings) (Window, error) {
	if err := settings.Validate(); err != nil {
		return Window{}, err
	}
	if len(changes) != settings.Window {
		return Window{}, fmt.Errorf("window has %d changes, want %d", len(changes), settings.Window)
	}
	w := Window{
		End:          changes[len(changes)-1].Commit,
		Changes:      changes,
		Files:        map[Class]Distribution{},
		settings:     settings,
		support:      map[Key][]int{},
		pairBase:     map[Key]int{},
		observations: make([]map[string]fileObservation, len(changes)),
	}
	counts := map[Class][]int{}
	for _, class := range []Class{Total, Code, Tests, Docs, Other, Maintenance} {
		counts[class] = make([]int, len(changes))
	}
	w.translation = NewTranslation(w.End, changes)
	for i, change := range changes {
		paths := change.remainingPaths()
		observed := map[string]fileObservation{}
		deleted := map[string]bool{}
		for _, p := range change.Structure.Deletions {
			deleted[p] = true
		}
		for _, split := range change.Structure.Splits {
			if !split.Retained {
				deleted[split.Source] = true
			}
		}
		for _, p := range paths {
			revision := change.Commit
			// A deletion observes the name on the old side of the step.
			if deleted[p.Path] {
				revision = change.Parent
			}
			observed[p.Path] = fileObservation{w.translation.Follow(Name{Path: p.Path, Revision: revision}).Name, revision}
		}
		w.observations[i] = observed
		counts[Total][i] = len(paths)
		counts[Maintenance][i] = len(change.TestEdits)
		for _, path := range change.TestEdits {
			name := observed[path].name
			key := Key{Measure: TestMaintenance, Path: name.Path, PathHistory: name.history()}
			w.support[key] = append(w.support[key], i)
		}
		for _, path := range paths {
			counts[path.Class][i]++
			if path.Class == Other {
				continue
			}
			name := observed[path.Path].name
			key := Key{Measure: Hot, Path: name.Path, PathHistory: name.history()}
			w.support[key] = append(w.support[key], i)
			if len(paths) > settings.PairFiles {
				continue
			}
			w.pairBase[key]++
			for _, companion := range paths {
				if path.Path != companion.Path {
					other := observed[companion.Path].name
					key := Key{Measure: Together, Path: name.Path, PathHistory: name.history(), Companion: other.Path, CompanionHistory: other.history()}
					w.support[key] = append(w.support[key], i)
				}
			}
		}
	}
	for class, values := range counts {
		w.Files[class] = distribution(values)
	}
	w.measureScope()
	for _, class := range []Class{Total, Code, Tests, Docs} {
		if s := w.Observation(Key{Measure: Wide, Class: class}); s.Qualifies() {
			w.Signals = append(w.Signals, s)
		}
	}
	for key := range w.support {
		s := w.Observation(key)
		if !key.Active() {
			w.Historical = append(w.Historical, s)
		} else if s.Qualifies() {
			w.Signals = append(w.Signals, s)
		}
	}
	slices.SortFunc(w.Signals, func(a, b Signal) int {
		return compareKeys(a.Key, b.Key)
	})
	slices.SortFunc(w.Historical, func(a, b Signal) int {
		return compareKeys(a.Key, b.Key)
	})
	return w, nil
}

// Observation returns the value and exact support of a key at End, even below
// its floor or after retirement. A quiet path has zero support, and a
// directional pair can have a nonzero denominator without any joint changes.
func (w Window) Observation(key Key) Signal {
	key = key.canonicalUnitPair()
	s := Signal{Key: key, Support: w.support[key]}
	s.Count = len(s.Support)
	switch key.Measure {
	case Wide:
		s.Threshold = map[Class]int{
			Total: w.settings.TotalP90,
			Code:  w.settings.CodeP90,
			Tests: w.settings.TestsP90,
			Docs:  w.settings.DocsP90,
		}[key.Class]
		d := w.Files[key.Class]
		s.Count = d.P90
		for i, n := range d.Counts {
			if n >= d.P90 {
				s.Support = append(s.Support, i)
			}
		}
	case Hot:
		s.Threshold, s.Denominator = w.settings.HotPercent, len(w.Changes)
	case Together:
		s.Threshold, s.CountThreshold = w.settings.TogetherPercent, w.settings.TogetherCount
		s.Denominator = w.pairBase[Key{Measure: Hot, Path: key.Path, PathHistory: key.PathHistory}]
	case TestMaintenance:
		s.Threshold = w.settings.TestCount
	case UnitShare:
		s.Threshold, s.Denominator = w.settings.UnitPercent, len(w.Changes)
	case UnitGrowth:
		s.Threshold, s.Count = w.settings.UnitGrowth, w.scope.growth[key]
	case CoupledUnits:
		s.Threshold, s.CountThreshold = w.settings.TogetherPercent, w.settings.TogetherCount
		names := key.Names(w.End)
		if len(names) == 2 {
			s.Denominator = len(w.scope.eligibleUnits[names[0]])
			s.OtherDenominator = len(w.scope.eligibleUnits[names[1]])
		}
	case SeparateGroups:
		return w.groupObservation(key)
	case GainSet:
		return w.gainObservation(key)
	}
	return s
}

func (s Signal) Qualifies() bool {
	if s.Threshold <= 0 || !s.Key.Active() {
		return false
	}
	switch s.Key.Measure {
	case Hot, Together, UnitShare:
		return s.Count >= s.CountThreshold && qualifies(s.Count, s.Denominator, s.Threshold)
	case CoupledUnits:
		return s.Count >= s.CountThreshold && qualifies(s.Count, s.Denominator, s.Threshold) &&
			qualifies(s.Count, s.OtherDenominator, s.Threshold)
	case SeparateGroups:
		return s.Groups != nil && len(s.Groups.First.Members) >= 2 && len(s.Groups.Second.Members) >= 2 &&
			s.Count >= s.Threshold &&
			int64(len(s.Groups.Overlap))*100 <= int64(s.Count)*int64(s.OverlapThreshold)
	case GainSet:
		return len(s.MemberGains) >= s.MinMembers && s.Infrequent >= 2 && s.Count >= s.Threshold
	default:
		return s.Count >= s.Threshold
	}
}

func qualifies(count, total, percent int) bool {
	return total > 0 && int64(count)*100 >= int64(total)*int64(percent)
}

type Median struct {
	Value        *float64
	Known, Total int
}

type CohortCost struct {
	Dollars, Attempts, FixRounds Median
	RecordedDollars              float64
	InexactAttempts              int
}

type CostComparison struct {
	Support, Rest CohortCost
}

// CompareCost compares supporting changes to all remaining changes.
func (w Window) CompareCost(s Signal) CostComparison {
	members := make(map[int]bool, len(s.Support))
	for _, i := range s.Support {
		members[i] = true
	}
	groups := map[bool][]Cost{}
	for i, change := range w.Changes {
		groups[members[i]] = append(groups[members[i]], change.Cost)
	}
	return CostComparison{Support: cohortCost(groups[true]), Rest: cohortCost(groups[false])}
}

func cohortCost(costs []Cost) CohortCost {
	var dollars, attempts, fixes []float64
	var result CohortCost
	for _, c := range costs {
		result.RecordedDollars += c.RecordedDollars
		result.InexactAttempts += c.InexactAttempts
		if c.Dollars != nil {
			dollars = append(dollars, *c.Dollars)
		}
		if c.Attempts != nil {
			attempts = append(attempts, float64(*c.Attempts))
		}
		if c.FixRounds != nil {
			fixes = append(fixes, float64(*c.FixRounds))
		}
	}
	result.Dollars = median(dollars, len(costs))
	result.Attempts = median(attempts, len(costs))
	result.FixRounds = median(fixes, len(costs))
	return result
}

func median(values []float64, total int) Median {
	m := Median{Known: len(values), Total: total}
	if len(values) > 0 {
		slices.Sort(values)
		m.Value = new((values[(len(values)-1)/2] + values[len(values)/2]) / 2)
	}
	return m
}

// Companions groups qualifying pairs for display while retaining their own supports.
func (w Window) Companions() map[string][]Signal {
	pairs := map[string][]Signal{}
	for _, s := range w.Signals {
		if s.Key.Measure == Together {
			pairs[s.Key.Path] = append(pairs[s.Key.Path], s)
		}
	}
	return pairs
}

// evidencePaths selects the implicated paths in lexical order.
func (w Window) evidencePaths(key Key, index int) []string {
	change := w.Changes[index]
	paths := map[string]bool{}
	names := key.Names(w.End)
	for _, p := range change.remainingPaths() {
		observation := w.fileAt(index, p.Path)
		name := observation.name
		if key.Measure == Wide && (key.Class == Total || key.Class == p.Class) || slices.Contains(names, name) {
			paths[p.Path] = true
		} else if key.Unit && p.Class == Code {
			// Earlier unit activity stays at the directory of the edit,
			// except when the whole directory moved.
			unit := w.unitName(p.Path, observation.revision)
			if slices.Contains(names, unit) {
				paths[p.Path] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(paths))
}

func (w Window) fileAt(index int, path string) fileObservation {
	if w.observations != nil {
		return w.observations[index][path]
	}
	return fileObservation{Name{Path: path, Revision: w.End}, w.Changes[index].Commit}
}
