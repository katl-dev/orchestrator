package spread

import (
	"maps"
	"path"
	"slices"
)

// ChangedDirectories includes every changed path, including tests and both
// sides of renames. Units are direct parent directories.
func ChangedDirectories(paths []ChangedPath) []string {
	dirs := map[string]bool{}
	for _, p := range paths {
		dirs[path.Dir(p.Path)] = true
	}
	return slices.Sorted(maps.Keys(dirs))
}

// MovementDirectories returns the source and destination units of structural
// work, including possible extractions for which no block match was found.
func (s Structure) MovementDirectories() []string {
	dirs := map[string]bool{}
	for _, m := range s.Moves {
		dirs[m.FromDir], dirs[m.ToDir] = true, true
	}
	for _, split := range s.Splits {
		dirs[split.SourceDir] = true
		for _, dir := range split.ExtractionDirs {
			dirs[dir] = true
		}
	}
	for _, dir := range s.PossibleExtractionDirs {
		dirs[dir] = true
	}
	for _, d := range s.Directories {
		dirs[d.From], dirs[d.To] = true, true
	}
	delete(dirs, "")
	return slices.Sorted(maps.Keys(dirs))
}

// OverlapHead describes a managed pull request observed on its current head.
// Ready is ordinary merge readiness, before applying the overlap preference.
// Callers omit unavailable observations and clear readiness for stale ones.
type OverlapHead struct {
	PR                    int
	Head, Base            string
	Changed, Movement     []string
	Ready, Behind, Queued bool
	Top, ReleasePath      bool
}

// OverlapsOlder identifies peers worth observing again before a merge.
// Readiness of the peer is checked separately against its current observation.
func (subject OverlapHead) OverlapsOlder(peer OverlapHead) bool {
	if !subject.Ready || subject.Queued || subject.Top || subject.ReleasePath ||
		subject.Head == "" || subject.Base == "" || len(subject.Movement) == 0 {
		return false
	}
	return peer.PR > 0 && peer.PR < subject.PR && peer.Head != "" && peer.Base == subject.Base &&
		slices.ContainsFunc(peer.Changed, func(dir string) bool {
			return slices.Contains(subject.Movement, dir)
		})
}

// OlderReadyOverlap chooses the oldest ready peer touching a movement unit.
// Strictly decreasing PR numbers bound waits even when both heads move code.
func OlderReadyOverlap(subject OverlapHead, peers []OverlapHead, direct bool) int {
	oldest := 0
	for _, peer := range peers {
		if !peer.Ready || peer.Queued || direct && peer.Behind || !subject.OverlapsOlder(peer) {
			continue
		}
		if oldest == 0 || peer.PR < oldest {
			oldest = peer.PR
		}
	}
	return oldest
}
