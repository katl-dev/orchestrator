package spread

import (
	"fmt"
	"path"
	"slices"
)

// Finding pins the original measure and its full membership before evidence
// limits. UnitFiles preserves the files of each original unit separately.
type Finding struct {
	Revision  string
	Key       Key
	Head      CandidateKind
	Groups    [2][]Name
	UnitFiles [][]Name
}

const (
	HeadRepeatSupport   Measure = "head repeated edits"
	HeadDecisionSupport Measure = "head decision additions"
)

func (w Window) Finding(signal Signal) Finding {
	f := Finding{Revision: w.End, Key: signal.Key}
	if signal.Groups != nil {
		f.Groups = [2][]Name{signal.Groups.First.Members, signal.Groups.Second.Members}
	}
	if signal.Key.Unit {
		for _, unit := range signal.Key.Names(w.End) {
			var files []Name
			for _, file := range w.Inventory(unit).After {
				files = append(files, Name{Path: file, Revision: w.End})
			}
			f.UnitFiles = append(f.UnitFiles, files)
		}
	}
	return f
}

// Cohort summarizes the spread and cost of a set of steps without storing
// copies of patches or per-step distributions.
type Cohort struct {
	Changes int
	Files   map[Class][2]int // median, p90
	Cost    CohortCost
}

func (w Window) summarize(support []int) Cohort {
	costs := make([]Cost, 0, len(support))
	for _, i := range support {
		costs = append(costs, w.Changes[i].Cost)
	}
	c := Cohort{Changes: len(support), Cost: cohortCost(costs)}
	if len(support) != 0 {
		c.Files = make(map[Class][2]int, len(w.Files))
		for class, files := range w.Files {
			var counts []int
			for _, i := range support {
				counts = append(counts, files.Counts[i])
			}
			d := distribution(counts)
			c.Files[class] = [2]int{d.Median, d.P90}
		}
	}
	return c
}

func (w Window) Summary() Cohort {
	all := make([]int, len(w.Changes))
	for i := range all {
		all[i] = i
	}
	return w.summarize(all)
}

type ComparedName struct {
	Original Name
	AtEnd    NameTranslation
	Support  Cohort
	Parts    []NamedCohort
}

type NamedCohort struct {
	Name Name
	Cohort
}

type ComparisonSide struct {
	End          string
	Measure      *Signal // nil when continuity of the original measure is unknown
	Support      int
	GroupSupport [3]int // each original group, then their intersection
	Names        []ComparedName
	Affected     Cohort
	Whole        Cohort
	Notes        []string
}

type Comparison struct {
	Before, After ComparisonSide
}

// TranslateFindingKey recovers a pinned key at a later repository cursor.
func TranslateFindingKey(git func(...string) ([]byte, error), classify func(string) Class, history []string, finding Finding, end string) (Key, error) {
	mapping, err := comparisonTranslation(git, classify, history, finding.Revision, end, nil)
	key, _ := mapping.TranslateKey(finding.Key, finding.Revision)
	return key, err
}

// CompareCorrection measures the same finding on the two supplied windows.
// History is the default branch in newest-first order. Movement reads can
// span the correction but only the supplied windows contribute observations.
func CompareCorrection(git func(...string) ([]byte, error), classify func(string) Class, history []string, before, after Window, f Finding) (Comparison, error) {
	if before.settings != after.settings {
		return Comparison{}, fmt.Errorf("correction windows need the same spread settings")
	}
	movement := map[string]Structure{}
	for _, w := range []Window{before, after} {
		for _, c := range w.Changes {
			movement[c.Commit] = c.Structure
		}
	}
	b, err := compareSide(git, classify, history, before, f, movement)
	if err != nil {
		return Comparison{}, err
	}
	a, err := compareSide(git, classify, history, after, f, movement)
	return Comparison{Before: b, After: a}, err
}

func compareSide(git func(...string) ([]byte, error), classify func(string) Class, history []string, w Window, f Finding, movement map[string]Structure) (ComparisonSide, error) {
	side := ComparisonSide{End: w.End, Whole: w.Summary()}
	if f.Revision == "" {
		side.Notes = append(side.Notes, "original revision unavailable")
		return side, nil
	}
	if !slices.Contains(history, f.Revision) {
		side.Notes = append(side.Notes, "history gap at original finding")
	}
	mapping, err := comparisonTranslation(git, classify, history, f.Revision, w.End, movement)
	if err != nil {
		return side, err
	}
	// A path present when the finding was recorded can vanish or split. The
	// file observations identify the old cohort and its parts independently.
	key, keyLinks := mapping.TranslateKey(f.Key, f.Revision)
	comparable := key.Active()
	if f.Head != "" {
		// A deletion leaves fewer original paths on which to observe the
		// edit. Splits and gaps break the identity needed for the measure.
		comparable = len(keyLinks) > 0 && !slices.ContainsFunc(keyLinks, func(link NameTranslation) bool {
			return link.Name.State == Lost || len(link.Successors) > 0
		})
	}
	var cohort []int
	add := func(original Name, link NameTranslation) []int {
		row := ComparedName{Original: original, AtEnd: link}
		support := w.nameSupport(link.Name)
		for _, part := range link.Successors {
			partSupport := w.nameSupport(part)
			row.Parts = append(row.Parts, NamedCohort{Name: part, Cohort: w.summarize(partSupport)})
			support = unionSupport(support, partSupport)
		}
		row.Support = w.summarize(support)
		cohort = unionSupport(cohort, support)
		side.Names = append(side.Names, row)
		return support
	}
	for i, original := range f.Key.Names(f.Revision) {
		link := keyLinks[i]
		if f.Key.Unit {
			// Measure the original files even if the unit's spelling survives.
			dirs := map[string]bool{}
			if i >= len(f.UnitFiles) || len(f.UnitFiles[i]) == 0 {
				side.Notes = append(side.Notes, "original unit inventory unavailable for "+original.Path)
				comparable = false
			} else {
				var unitSupport []int
				split := false
				for _, file := range f.UnitFiles[i] {
					fileLink := mapping.Follow(file)
					unitSupport = unionSupport(unitSupport, add(file, fileLink))
					split = split || len(fileLink.Successors) != 0
					for _, n := range append([]Name{fileLink.Name}, fileLink.Successors...) {
						if n.State == Live {
							dirs[path.Dir(n.Path)] = true
						}
					}
				}
				side.Names = append(side.Names, ComparedName{Original: original, AtEnd: link, Support: w.summarize(unitSupport)})
				if split || len(dirs) != 1 || !dirs[link.Name.Path] {
					comparable = false
					side.Notes = append(side.Notes, "original unit files changed scope for "+original.Path)
				}
			}
		} else {
			add(original, link)
		}
	}
	signal := w.Observation(key)
	switch {
	case f.Head != "":
		var err error
		signal, err = w.observeHeadCohort(git, classify, key, f.Head)
		if err != nil {
			return side, err
		}
	case f.Key.Measure == SeparateGroups:
		var groups [2][]Name
		for i, group := range f.Groups {
			for _, member := range group {
				link := mapping.Follow(member)
				if link.Name.State != Live {
					comparable = false
				}
				groups[i] = append(groups[i], link.Name)
			}
			if len(group) == 0 {
				comparable = false
				side.Notes = append(side.Notes, "original group membership unavailable")
			}
		}
		signal = w.ObserveGroups(key, groups[0], groups[1])
		g := signal.Groups
		side.GroupSupport = [3]int{len(g.First.Support), len(g.Second.Support), len(g.Overlap)}
	}
	if comparable {
		// For unit measures the cohort remains the original code files. For
		// other comparable measures it is the support of the original signal.
		if !f.Key.Unit {
			cohort = signal.Support
		}
		qualifying := f.Head != "" || signal.Qualifies()
		side.Support = len(signal.Support)
		signal.Support, signal.Groups = nil, nil
		side.Measure = &signal
		if !qualifying {
			side.Notes = append(side.Notes, "below threshold")
		}
	} else {
		side.Notes = append(side.Notes, "original measure incomparable")
	}
	side.Affected = w.summarize(cohort)
	return side, nil
}

func (w Window) nameSupport(name Name) []int {
	if name.State == Lost {
		return nil
	}
	var support []int
	for i, observed := range w.observations {
		for _, p := range observed {
			if p.name == name {
				support = append(support, i)
				break
			}
		}
	}
	return support
}

func (w Window) observeHeadCohort(git func(...string) ([]byte, error), classify func(string) Class, key Key, kind CandidateKind) (Signal, error) {
	key.Measure = HeadRepeatSupport
	s := Signal{Key: key, Threshold: w.settings.RepeatFiles, Denominator: len(w.Changes)}
	if kind == AuthorDecision {
		s.Threshold = w.settings.DecisionFiles
		s.Key.Measure = HeadDecisionSupport
	}
	members := key.Names(w.End)
	for i, change := range w.Changes {
		eligible := func(p string) bool {
			n, ok := w.observations[i][p]
			return ok && slices.Contains(members, n.name) && (classify(p) == Code || classify(p) == Tests)
		}
		possible := 0
		for _, p := range change.remainingPaths() {
			if eligible(p.Path) {
				possible++
			}
		}
		if possible < s.Threshold {
			continue
		}
		facts, err := readTreeChange(git, change.Parent, change.Commit, classify)
		if err != nil {
			return s, err
		}
		if kind == AuthorDecision {
			added := map[string]bool{}
			for _, h := range facts.hunks {
				if n, _ := nonblankEdits(h); n > 0 && eligible(h.New.Path) {
					added[h.New.Path] = true
				}
			}
			if len(added) < s.Threshold {
				continue
			}
		} else {
			found := false
			for _, paths := range repeatedSites(facts, eligible) {
				if len(paths) >= s.Threshold {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		s.Support = append(s.Support, i)
	}
	s.Count = len(s.Support)
	return s, nil
}

// comparisonTranslation follows first-parent movement even between measured
// windows. For the unusual case where the finding falls after the earlier
// window, reverse only one-to-one moves. Creations and split parts have no
// inferred predecessor.
func comparisonTranslation(git func(...string) ([]byte, error), classify func(string) Class, history []string, from, end string, movement map[string]Structure) (Translation, error) {
	a, b := slices.Index(history, from), slices.Index(history, end)
	if a < 0 || b < 0 || a == b {
		return NewTranslation(end, nil), nil
	}
	var steps []Change
	for i := max(a, b) - 1; i >= min(a, b); i-- {
		old, new := history[i+1], history[i]
		structure, ok := movement[new]
		if !ok {
			facts, err := readTreeChange(git, old, new, classify)
			if err != nil {
				return Translation{}, err
			}
			structure = facts.structure
			if movement != nil {
				movement[new] = structure
			}
		}
		step := Change{Parent: old, Commit: new, Structure: structure}
		if a < b {
			step = Change{Parent: new, Commit: old, Structure: reverseMovement(structure)}
		}
		steps = append(steps, step)
	}
	if a < b {
		slices.Reverse(steps)
	}
	return NewTranslation(end, steps), nil
}

func reverseMovement(forward Structure) Structure {
	back := Structure{Deletions: slices.Clone(forward.Creations)}
	for _, m := range forward.Moves {
		back.Moves = append(back.Moves, Move{From: m.To, To: m.From})
	}
	for _, m := range forward.Directories {
		back.Directories = append(back.Directories, DirectoryMove{From: m.To, To: m.From})
	}
	for _, split := range forward.Splits {
		back.Deletions = append(back.Deletions, split.Destinations...)
		if split.Retained {
			back.Deletions = append(back.Deletions, split.Source)
		}
	}
	return back
}
