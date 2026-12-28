package spread

import (
	"maps"
	"path"
	"slices"
)

// Group lists the member identities and all eligible changes touching them
// while they were in the measured unit.
type Group struct {
	Members []Name
	Support []int
}

type GroupPair struct {
	First, Second Group
	Overlap       []int
}

// SupportCounts gives each group's support followed by their intersection.
func (g *GroupPair) SupportCounts() [3]int {
	if g == nil {
		return [3]int{}
	}
	return [3]int{len(g.First.Support), len(g.Second.Support), len(g.Overlap)}
}

// UnitInventory retains the endpoint path lists, with directory moves followed
// to the window end. The original paths and Change.Structure show transfers.
type UnitInventory struct {
	Before, After []string
}

type scopeMeasurements struct {
	inventories   map[Name]UnitInventory
	growth        map[Key]int
	eligibleUnits map[Name][]int
	unitFiles     map[Name]map[Name][]int
	groups        map[Key]Signal
	gains         map[Name][]int
	eligible      int
}

func unitKey(measure Measure, unit Name) Key {
	return Key{Measure: measure, Unit: true, Path: unit.Path, PathHistory: unit.history()}
}

func (w Window) unitName(file, revision string) Name {
	return w.translation.Follow(Name{Path: path.Dir(file), Revision: revision, Unit: true}).Name
}

// Inventory returns the direct code files at the endpoints for the named unit.
func (w Window) Inventory(unit Name) UnitInventory {
	return w.scope.inventories[unit]
}

func (w *Window) measureScope() {
	w.scope = scopeMeasurements{
		inventories:   map[Name]UnitInventory{},
		growth:        map[Key]int{},
		eligibleUnits: map[Name][]int{},
		unitFiles:     map[Name]map[Name][]int{},
		groups:        map[Key]Signal{},
		gains:         map[Name][]int{},
	}
	first, last := w.Changes[0], w.Changes[len(w.Changes)-1]
	for dir, files := range first.CodeBefore {
		unit := w.translation.Follow(Name{Path: dir, Revision: first.Parent, Unit: true}).Name
		inventory := w.scope.inventories[unit]
		inventory.Before = files
		w.scope.inventories[unit] = inventory
	}
	for dir, files := range last.CodeAfter {
		unit := Name{Path: dir, Revision: w.End, Unit: true}
		inventory := w.scope.inventories[unit]
		inventory.After = files
		w.scope.inventories[unit] = inventory
	}
	var gainLists []map[Name]bool
	for i, change := range w.Changes {
		units := map[Name]map[Name]bool{}
		for _, p := range change.remainingPaths() {
			if p.Class != Code {
				continue
			}
			observation := w.observations[i][p.Path]
			unit := w.unitName(p.Path, observation.revision)
			if units[unit] == nil {
				units[unit] = map[Name]bool{}
			}
			units[unit][observation.name] = true
		}
		for unit := range units {
			key := unitKey(UnitShare, unit)
			w.support[key] = append(w.support[key], i)
		}
		w.recordGrowth(i, change)
		if len(change.remainingPaths()) > w.settings.PairFiles {
			continue
		}
		w.scope.eligible++
		w.recordUnitPairs(i, units)
		gains := map[Name]bool{}
		for _, p := range change.Gains {
			if observation, ok := w.observations[i][p]; ok {
				gains[observation.name] = true
			}
		}
		for name := range gains {
			w.scope.gains[name] = append(w.scope.gains[name], i)
		}
		gainLists = append(gainLists, gains)
	}
	for unit, files := range w.scope.unitFiles {
		w.discoverGroups(unit, files)
	}
	w.discoverGains(gainLists)
}

func (w *Window) recordGrowth(index int, change Change) {
	classes := map[string]Class{}
	for _, p := range change.Paths {
		classes[p.Path] = p.Class
	}
	created := map[Key]bool{}
	for _, p := range change.Structure.Creations {
		if classes[p] == Code {
			key := unitKey(UnitGrowth, w.unitName(p, change.Commit))
			w.scope.growth[key]++
			created[key] = true
		}
	}
	for _, p := range change.Structure.Deletions {
		if classes[p] == Code {
			key := unitKey(UnitGrowth, w.unitName(p, change.Parent))
			w.scope.growth[key]--
			// Retain removal-only observations, with empty creating support.
			if _, ok := w.support[key]; !ok {
				w.support[key] = nil
			}
		}
	}
	for key := range created {
		w.support[key] = append(w.support[key], index)
	}
}

func (w *Window) recordUnitPairs(index int, units map[Name]map[Name]bool) {
	names := sortedNames(slices.Collect(maps.Keys(units)))
	for i, unit := range names {
		w.scope.eligibleUnits[unit] = append(w.scope.eligibleUnits[unit], index)
		if w.scope.unitFiles[unit] == nil {
			w.scope.unitFiles[unit] = map[Name][]int{}
		}
		for file := range units[unit] {
			w.scope.unitFiles[unit][file] = append(w.scope.unitFiles[unit][file], index)
		}
		for _, companion := range names[i+1:] {
			key := unitKey(CoupledUnits, unit)
			key.Companion, key.CompanionHistory = companion.Path, companion.history()
			key = key.canonicalUnitPair()
			w.support[key] = append(w.support[key], index)
		}
	}
}

// intersectSupport intersects increasing, distinct change indices.
func intersectSupport(a, b []int) []int {
	var joint []int
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			joint = append(joint, a[i])
			i++
			j++
		}
	}
	return joint
}

func unionSupport(a, b []int) []int {
	both := append(slices.Clone(a), b...)
	slices.Sort(both)
	return slices.Compact(both)
}

func (w *Window) discoverGroups(unit Name, files map[Name][]int) {
	// End inventory and original directory membership both matter. A file
	// transferred into the unit cannot bring its earlier activity with it.
	var members []Name
	for _, p := range w.scope.inventories[unit].After {
		name := Name{Path: p, Revision: w.End}
		if len(files[name]) != 0 {
			members = append(members, name)
		}
	}
	members = sortedNames(members)
	// Build edges only among files sharing an eligible change in this unit.
	byChange := map[int][]int{}
	for i, name := range members {
		for _, change := range files[name] {
			byChange[change] = append(byChange[change], i)
		}
	}
	type edge struct{ a, b int }
	links := map[edge]int{}
	for _, indices := range byChange {
		for i, a := range indices {
			for _, b := range indices[i+1:] {
				links[edge{a, b}]++
			}
		}
	}
	neighbors := make([][]int, len(members))
	for e, count := range links {
		if count >= w.settings.GroupCount {
			neighbors[e.a] = append(neighbors[e.a], e.b)
			neighbors[e.b] = append(neighbors[e.b], e.a)
		}
	}
	var components [][]Name
	seen := make([]bool, len(members))
	for i := range members {
		if seen[i] || len(neighbors[i]) == 0 {
			continue
		}
		queue := []int{i}
		seen[i] = true
		var component []Name
		for j := 0; j < len(queue); j++ {
			v := queue[j]
			component = append(component, members[v])
			for _, next := range neighbors[v] {
				if !seen[next] {
					seen[next] = true
					queue = append(queue, next)
				}
			}
		}
		components = append(components, sortedNames(component))
	}
	key := unitKey(SeparateGroups, unit)
	for i, a := range components {
		for _, b := range components[i+1:] {
			s := w.ObserveGroups(key, a, b)
			best, exists := w.scope.groups[key]
			// Components are visited in lexical member order; retain the
			// first pair on an exact tie.
			if !exists || betterGroups(s, best) {
				w.scope.groups[key] = s
				w.support[key] = s.Support
			}
		}
	}
}

func betterGroups(candidate, best Signal) bool {
	if candidate.Qualifies() != best.Qualifies() {
		return candidate.Qualifies()
	}
	if candidate.Count != best.Count {
		return candidate.Count > best.Count
	}
	// With equal smaller supports, the smaller overlap count is the
	// smaller overlap fraction as well.
	return len(candidate.Groups.Overlap) < len(best.Groups.Overlap)
}

func (w Window) groupObservation(key Key) Signal {
	if signal, ok := w.scope.groups[key]; ok {
		return signal
	}
	return Signal{Key: key, Threshold: w.settings.TogetherCount, OverlapThreshold: w.settings.GroupOverlapPercent}
}

// ObserveGroups measures supplied memberships translated to End even when the
// current connected components no longer rediscover them. The key remains the
// unit identity.
func (w Window) ObserveGroups(key Key, first, second []Name) Signal {
	signal := Signal{Key: key, Threshold: w.settings.TogetherCount, OverlapThreshold: w.settings.GroupOverlapPercent}
	unit := keyName(key.Path, key.PathHistory, w.End, true)
	group := func(names []Name) Group {
		g := Group{Members: sortedNames(slices.Clone(names))}
		for _, name := range g.Members {
			g.Support = unionSupport(g.Support, w.scope.unitFiles[unit][name])
		}
		return g
	}
	a, b := group(first), group(second)
	signal.Groups = &GroupPair{First: a, Second: b, Overlap: intersectSupport(a.Support, b.Support)}
	signal.Count = min(len(a.Support), len(b.Support))
	signal.Support = unionSupport(a.Support, b.Support)
	return signal
}

func (w *Window) discoverGains(lists []map[Name]bool) {
	seen := map[Key]bool{}
	for i, a := range lists {
		if len(a) < w.settings.DecisionFiles {
			continue
		}
		for _, b := range lists[i+1:] {
			var members []Name
			for name := range a {
				if b[name] {
					members = append(members, name)
				}
			}
			if len(members) < w.settings.DecisionFiles {
				continue
			}
			key := (Key{Measure: GainSet}).WithMembers(members)
			if seen[key] {
				continue
			}
			seen[key] = true
			s := w.gainObservation(key)
			if s.Infrequent >= 2 {
				w.support[key] = s.Support
			}
		}
	}
}

func (w Window) gainObservation(key Key) Signal {
	s := Signal{Key: key, Threshold: w.settings.GainCount, Denominator: w.scope.eligible, MinMembers: w.settings.DecisionFiles}
	for i, name := range key.memberNames(w.End) {
		support := w.scope.gains[name]
		s.MemberGains = append(s.MemberGains, len(support))
		if !qualifies(len(support), w.scope.eligible, w.settings.HotPercent) {
			s.Infrequent++
		}
		if i == 0 {
			s.Support = support
		} else {
			s.Support = intersectSupport(s.Support, support)
		}
	}
	s.Count = len(s.Support)
	return s
}
