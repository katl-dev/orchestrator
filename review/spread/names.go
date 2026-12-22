package spread

import (
	"cmp"
	"slices"
	"strings"
)

// Name identifies a file (or direct directory unit) at a pinned revision.
// An ended name retains its last revision, even if that spelling is reused.
type Name struct {
	Path, Revision string
	Unit           bool
	State          NameState
}

type NameState string

const (
	Live    NameState = ""
	Retired NameState = "retired"
	Lost    NameState = "lost"
)

// NameTranslation retains a broken identity and the related parts separately.
// Successors are evidence for comparisons, never interchangeable identities.
type NameTranslation struct {
	Name       Name
	Successors []Name
}

// Translation follows pinned tree changes toward End. Missing steps leave the
// name unresolved at its last known revision. It can also describe a single
// tree comparison between successive measured PR heads.
type Translation struct {
	End   string
	steps map[string]nameStep
}

type nameStep struct {
	end          string
	index        int
	files, units map[string]nameChange
}

type nameChange struct {
	to         string
	successors []string
}

// NewTranslation uses the movement facts, including steps with no moves.
// The caller supplies the steps since its pinned cursor (or observation).
func NewTranslation(end string, changes []Change) Translation {
	t := Translation{End: end, steps: make(map[string]nameStep, len(changes))}
	for i, change := range changes {
		if change.Commit == "" || change.Parent == "" || change.Parent == change.Commit {
			continue
		}
		// Two supplied successors of a revision cannot establish a unique
		// first-parent chain. Keep the step unusable at that revision.
		if _, exists := t.steps[change.Parent]; exists {
			t.steps[change.Parent] = nameStep{}
			continue
		}
		s := nameStep{end: change.Commit, index: i, files: map[string]nameChange{}, units: map[string]nameChange{}}
		for _, p := range change.Structure.Deletions {
			s.files[p] = nameChange{}
		}
		for _, m := range change.Structure.Moves {
			s.files[m.From] = nameChange{to: m.To}
		}
		for _, split := range change.Structure.Splits {
			// A split always ends the name, even with just one extracted part.
			parts := slices.Clone(split.Destinations)
			if split.Retained {
				parts = append(parts, split.Source)
			}
			s.files[split.Source] = nameChange{successors: parts}
		}
		for _, p := range change.Structure.EmptiedDirectories {
			s.units[p] = nameChange{}
		}
		for _, m := range change.Structure.Directories {
			s.units[m.From] = nameChange{to: m.To}
		}
		t.steps[change.Parent] = s
	}
	return t
}

// ReadTreeTranslation compares measured trees directly, including across a
// rebase. The mapping is local to those two trees, not default-branch history.
func ReadTreeTranslation(git func(...string) ([]byte, error), from, to string, classify func(string) Class) (Translation, error) {
	return ReadTreeTranslations(git, from, []string{to}, classify)
}

// ReadTreeTranslations follows successive measured trees so an exact rename
// remains identifiable even if a later edit changes most of the renamed file.
func ReadTreeTranslations(git func(...string) ([]byte, error), from string, revisions []string, classify func(string) Class) (Translation, error) {
	var changes []Change
	for _, to := range revisions {
		facts, err := readTreeChange(git, from, to, classify)
		if err != nil {
			return Translation{}, err
		}
		changes = append(changes, Change{Parent: from, Commit: to, Structure: facts.structure})
		from = to
	}
	return NewTranslation(from, changes), nil
}

// Follow translates a name without changing the original identity. Each
// successor is followed through the remaining steps for cohort evidence.
func (t Translation) Follow(name Name) NameTranslation {
	return t.follow(name, -1)
}

func (t Translation) follow(name Name, after int) NameTranslation {
	if name.State != Live {
		return NameTranslation{Name: name}
	}
	if name.Revision == "" || t.End == "" {
		name.State = Lost
		return NameTranslation{Name: name}
	}
	for name.Revision != t.End {
		step, ok := t.steps[name.Revision]
		if !ok || step.end == "" || step.index <= after {
			name.State = Lost
			break
		}
		after = step.index
		names := step.files
		if name.Unit {
			names = step.units
		}
		if next, changed := names[name.Path]; changed {
			if next.to != "" {
				name.Path = next.to
			} else {
				name.State = Retired
				result := NameTranslation{Name: name}
				for _, p := range next.successors {
					part := t.follow(Name{Path: p, Revision: step.end, Unit: name.Unit}, after)
					result.Successors = append(result.Successors, part.Name)
					result.Successors = append(result.Successors, part.Successors...)
				}
				result.Successors = sortedNames(result.Successors)
				return result
			}
		}
		name.Revision = step.end
	}
	return NameTranslation{Name: name}
}

// FollowCohort returns individual translations, including ended names and
// successor evidence, and the deduplicated live union at the destination.
func (t Translation) FollowCohort(names []Name) (links []NameTranslation, live []Name) {
	for _, name := range names {
		link := t.Follow(name)
		links = append(links, link)
		if link.Name.State == Live {
			live = append(live, link.Name)
		}
		for _, part := range link.Successors {
			if part.State == Live {
				live = append(live, part)
			}
		}
	}
	return links, sortedNames(live)
}

func sortedNames(names []Name) []Name {
	slices.SortFunc(names, func(a, b Name) int {
		if order := cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Revision, b.Revision), cmp.Compare(a.State, b.State)); order != 0 {
			return order
		}
		if a.Unit == b.Unit {
			return 0
		}
		if a.Unit {
			return 1
		}
		return -1
	})
	return slices.Compact(names)
}

// Active keys are relative to the owner's pinned end. Historical key parts
// carry the revision and state explicitly, so they never match a live path.
func (n Name) history() string {
	if n.State == Live {
		return ""
	}
	return string(n.State) + ":" + n.Revision
}

func keyName(path, history, end string, unit bool) Name {
	if history == "" {
		return Name{Path: path, Revision: end, Unit: unit}
	}
	state, revision, _ := strings.Cut(history, ":")
	return Name{Path: path, Revision: revision, Unit: unit, State: NameState(state)}
}

// WithMembers constructs a comparable set key for files sharing a pinned end.
// Git file names cannot contain NUL, so each path and historical qualification
// has an unambiguous boundary.
func (k Key) WithMembers(names []Name) Key {
	canonical := make([]Name, 0, len(names))
	for _, n := range names {
		if n.State == Live {
			n.Revision = ""
		}
		n.Unit = false
		canonical = append(canonical, n)
	}
	var fields []string
	for _, n := range sortedNames(canonical) {
		fields = append(fields, n.Path, n.history())
	}
	k.Members = strings.Join(fields, "\x00")
	return k
}

// Names returns the key's complete affected names at its pinned end. For
// directional pairs the primary file precedes its companion.
func (k Key) Names(end string) []Name {
	var names []Name
	if k.Path != "" {
		names = append(names, keyName(k.Path, k.PathHistory, end, k.Unit))
	}
	if k.Companion != "" {
		names = append(names, keyName(k.Companion, k.CompanionHistory, end, k.Unit))
	}
	return append(names, k.memberNames(end)...)
}

func (k Key) memberNames(end string) []Name {
	var names []Name
	if k.Members != "" {
		fields := strings.Split(k.Members, "\x00")
		for i := 0; i+1 < len(fields); i += 2 {
			names = append(names, keyName(fields[i], fields[i+1], end, false))
		}
	}
	return names
}

// TranslateKey advances a saved or late key, leaving the original untouched.
// Store callers carry their disposition to the returned key, and retain the
// links separately for reporting. Unit pairs are unordered, file pairs are not.
func (t Translation) TranslateKey(key Key, from string) (Key, []NameTranslation) {
	var links []NameTranslation
	follow := func(n Name) Name {
		link := t.Follow(n)
		links = append(links, link)
		return link.Name
	}
	if key.Path != "" {
		n := follow(keyName(key.Path, key.PathHistory, from, key.Unit))
		key.Path, key.PathHistory = n.Path, n.history()
	}
	if key.Companion != "" {
		n := follow(keyName(key.Companion, key.CompanionHistory, from, key.Unit))
		key.Companion, key.CompanionHistory = n.Path, n.history()
		key = key.canonicalUnitPair()
	}
	if key.Members != "" {
		members := key.memberNames(from)
		for i, name := range members {
			members[i] = follow(name)
		}
		key = key.WithMembers(members)
	}
	return key, links
}

func (k Key) canonicalUnitPair() Key {
	if k.Unit && k.Companion != "" && (k.Path > k.Companion || k.Path == k.Companion && k.PathHistory > k.CompanionHistory) {
		k.Path, k.Companion = k.Companion, k.Path
		k.PathHistory, k.CompanionHistory = k.CompanionHistory, k.PathHistory
	}
	return k
}

// Active reports whether every name can be used for selection at the key's end.
func (k Key) Active() bool {
	if k.PathHistory != "" || k.CompanionHistory != "" {
		return false
	}
	for _, name := range k.memberNames("") {
		if name.State != Live {
			return false
		}
	}
	return true
}
