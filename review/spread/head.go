package spread

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"iter"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/gitdiff"
)

const (
	maxCandidates = 5
	maxSites      = 5
	evidenceBytes = 64 * 1024
)

// Edit is the ordered replacement after removing common outer text.
type Edit struct {
	Before, After string
}

// Site identifies the original lines of one occurrence on each side.
type Site struct {
	Path             string
	OldLine, NewLine int
	Before, After    string
}

type Candidate struct {
	Number             int
	ID                 string
	Edit               Edit
	Paths              []string
	FileCount          int
	Sites              []Site
	OmittedSites       int
	OmittedPaths       int
	OmittedBeforeBytes int
	OmittedAfterBytes  int
}

type Head struct {
	Revision string
	// Paths is the complete changed path list. RemainingPaths has the paths
	// with residual edits after applying Structure.
	Paths             []ChangedPath
	RemainingPaths    []ChangedPath
	Structure         Structure
	Candidates        []Candidate
	OmittedCandidates int
	// Identities includes every qualifying candidate, with complete edit and
	// membership before display limits. Keep it with the measured revision.
	Identities []HeadIdentity
}

type HeadIdentity struct {
	ID   string
	Edit Edit
	Key  Key
}

// MatchHead matches earlier candidate IDs to current IDs after translating
// their complete file memberships. The IDs of both reviews remain unchanged.
func MatchHead(previous, current Head, translation Translation) map[string]string {
	matches := map[string]string{}
	if translation.End != current.Revision || previous.Revision == "" || current.Revision == "" {
		return matches
	}
	currentIDs := map[string]bool{}
	for _, item := range current.Identities {
		currentIDs[item.ID] = true
	}
	for _, item := range previous.Identities {
		key, _ := translation.TranslateKey(item.Key, previous.Revision)
		if !key.Active() {
			continue
		}
		var paths []string
		for _, name := range key.Names(current.Revision) {
			paths = append(paths, name.Path)
		}
		id := identity(item.Edit, paths)
		if currentIDs[id] {
			matches[item.ID] = id
		}
	}
	return matches
}

// MeasureHead compares a checked head with the merge base of its own base.
// The callback supplies Git stdout verbatim and owns execution and timeouts.
// The classifier supplies the resolved class of each changed path.
func MeasureHead(git func(...string) ([]byte, error), base, head string, classify func(string) Class, settings Settings) (Head, error) {
	return measureHead(git, base, head, classify, settings, nil)
}

// SurvivingHead selects previously judged identities even if newer edits push
// them below the display limit.
func SurvivingHead(git func(...string) ([]byte, error), base, head string, classify func(string) Class, settings Settings, selected map[string]bool) (Head, error) {
	return measureHead(git, base, head, classify, settings, selected)
}

func measureHead(git func(...string) ([]byte, error), base, head string, classify func(string) Class, settings Settings, selected map[string]bool) (Head, error) {
	if err := settings.Validate(); err != nil {
		return Head{}, err
	}
	mergeBase, err := git("merge-base", base, head)
	if err != nil {
		return Head{}, err
	}
	from := strings.TrimSpace(string(mergeBase))
	change, err := readTreeChange(git, from, head, classify)
	if err != nil {
		return Head{}, err
	}
	eligible := map[string]bool{}
	for _, path := range change.remaining {
		if path.Class == Code || path.Class == Tests {
			eligible[path.Path] = true
		}
	}
	result := Head{Revision: head, Paths: change.paths, RemainingPaths: change.remaining, Structure: change.structure}
	if len(eligible) < settings.RepeatFiles {
		return result, nil
	}
	groups := map[Edit]map[string]Site{}
	for _, hunk := range change.hunks {
		if hunk.Old.Path == "" || !eligible[hunk.New.Path] {
			continue
		}
		for site := range pairedLines(hunk.Hunk) {
			if hunk.old[site.OldLine].removed || hunk.new[site.NewLine].removed {
				continue
			}
			edit, ok := replacement(site.Before, site.After)
			if !ok {
				continue
			}
			if groups[edit] == nil {
				groups[edit] = map[string]Site{}
			}
			// Keep the first occurrence in patch order for each path.
			if _, seen := groups[edit][site.Path]; !seen {
				groups[edit][site.Path] = site
			}
		}
	}
	for edit, sites := range groups {
		if len(sites) < settings.RepeatFiles {
			continue
		}
		paths := slices.Sorted(maps.Keys(sites))
		id := identity(edit, paths)
		var names []Name
		for _, path := range paths {
			names = append(names, Name{Path: path, Revision: head})
		}
		result.Identities = append(result.Identities, HeadIdentity{ID: id, Edit: edit, Key: (Key{}).WithMembers(names)})
		if selected != nil && !selected[id] {
			continue
		}
		result.Candidates = append(result.Candidates, Candidate{
			ID: id, Edit: edit, Paths: paths, FileCount: len(paths),
		})
	}
	slices.SortFunc(result.Identities, func(a, b HeadIdentity) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(result.Candidates, func(a, b Candidate) int {
		return cmp.Or(cmp.Compare(b.FileCount, a.FileCount),
			cmp.Compare(a.Edit.Before, b.Edit.Before), cmp.Compare(a.Edit.After, b.Edit.After))
	})
	if selected == nil && len(result.Candidates) > maxCandidates {
		result.OmittedCandidates = len(result.Candidates) - maxCandidates
		result.Candidates = result.Candidates[:maxCandidates]
	}
	for i := range result.Candidates {
		candidate := &result.Candidates[i]
		candidate.Number = i + 1
		// Keep counts and identity first, then edit text, sites and path names.
		allowance := evidenceAllowance(len(result.Candidates))
		fullEdit, fullPaths := candidate.Edit, candidate.Paths
		candidate.Edit.Before, candidate.OmittedBeforeBytes = fitString(fullEdit.Before, allowance/4)
		candidate.Edit.After, candidate.OmittedAfterBytes = fitString(fullEdit.After, allowance/4)
		candidate.Paths = nil
		candidate.OmittedPaths = candidate.FileCount
		candidate.OmittedSites = candidate.FileCount
		budget := newElementBudget(allowance, candidate)
		for _, path := range fullPaths[:min(maxSites, candidate.FileCount)] {
			site := groups[fullEdit][path]
			if !budget.admit(site) {
				break
			}
			candidate.Sites = append(candidate.Sites, site)
		}
		candidate.OmittedSites = candidate.FileCount - len(candidate.Sites)
		for _, path := range fullPaths {
			if !budget.admit(path) {
				break
			}
			candidate.Paths = append(candidate.Paths, path)
		}
		candidate.OmittedPaths = candidate.FileCount - len(candidate.Paths)
	}
	return result, nil
}

// fitString keeps the longest whole-character prefix within the JSON byte
// limit. Encoding can expand bytes, so only offsets up to limit can fit.
func fitString(s string, limit int) (kept string, omittedBytes int) {
	var boundaries []int
	for end := range s {
		if end > limit {
			break
		}
		boundaries = append(boundaries, end)
	}
	if len(s) <= limit {
		boundaries = append(boundaries, len(s))
	}
	firstTooLarge := sort.Search(len(boundaries), func(i int) bool {
		encoded, _ := json.Marshal(s[:boundaries[i]])
		return len(encoded) > limit
	})
	end := boundaries[max(0, firstTooLarge-1)]
	return s[:end], len(s) - end
}

// pairedLines pairs each deletion run only with its following addition run.
// The no-newline marker is metadata, so it neither advances the line number
// nor interrupts the run. Context separates runs.
func pairedLines(hunk gitdiff.Hunk) iter.Seq[Site] {
	return func(yield func(Site) bool) {
		oldLine, newLine := hunk.Old.Line, hunk.New.Line
		var deleted []Site
		added := 0
		for _, line := range hunk.Lines {
			switch line[0] {
			case '-':
				if added > 0 {
					deleted, added = deleted[:0], 0
				}
				deleted = append(deleted, Site{Path: hunk.New.Path, OldLine: oldLine, Before: line[1:]})
				oldLine++
			case '+':
				if added < len(deleted) {
					site := deleted[added]
					site.NewLine, site.After = newLine, line[1:]
					if !yield(site) {
						return
					}
				}
				added++
				newLine++
			case ' ':
				deleted, added = deleted[:0], 0
				oldLine++
				newLine++
			}
		}
	}
}

// replacement removes a common prefix first and then a common suffix. Compare
// whole UTF-8 characters, preserving the original bytes of the remaining text.
func replacement(before, after string) (Edit, bool) {
	before, after = strings.TrimSpace(before), strings.TrimSpace(after)
	if before == "" || after == "" || before == after {
		return Edit{}, false
	}
	for before != "" && after != "" {
		_, a := utf8.DecodeRuneInString(before)
		_, b := utf8.DecodeRuneInString(after)
		if before[:a] != after[:b] {
			break
		}
		before, after = before[a:], after[b:]
	}
	for before != "" && after != "" {
		_, a := utf8.DecodeLastRuneInString(before)
		_, b := utf8.DecodeLastRuneInString(after)
		if before[len(before)-a:] != after[len(after)-b:] {
			break
		}
		before, after = before[:len(before)-a], after[:len(after)-b]
	}
	return Edit{Before: before, After: after}, true
}

func identity(edit Edit, paths []string) string {
	// Quote each field to preserve unambiguous boundaries and raw path bytes.
	hash := sha256.New()
	for _, value := range append([]string{edit.Before, edit.After}, paths...) {
		_, _ = hash.Write([]byte(strconv.Quote(value)))
	}
	return hex.EncodeToString(hash.Sum(nil))
}
