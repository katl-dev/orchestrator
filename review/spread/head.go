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
	"github.com/katl-dev/orchestrator/roles"
)

const (
	maxCandidates = roles.MaxSpreadCandidates
	maxSites      = 5
	evidenceBytes = 64 * 1024
)

// Reserve space for the brief's evidence labels and omission messages.
const headEvidenceLabelBytes = 256

// Edit is the ordered replacement after removing common outer text.
type Edit struct {
	Before, After string
}

// Site identifies the original lines of one occurrence on each side.
type Site struct {
	Path               string
	OldLine, NewLine   int
	Before, After      string
	OmittedBeforeBytes int `json:",omitempty"`
	OmittedAfterBytes  int `json:",omitempty"`
}

type Candidate struct {
	Number             int
	ID                 string
	Kind               CandidateKind `json:",omitempty"`
	Decision           string        `json:",omitempty"`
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
	Decisions  []CheckedDecision
	Discarded  []roles.DecisionSite
}

type CandidateKind string

const (
	RepeatedEdit   CandidateKind = "repeat"
	AuthorDecision CandidateKind = "decision"
)

type HeadIdentity struct {
	Kind         CandidateKind
	Decision     string
	CheckedSites []CheckedSite
	ID           string
	Edit         Edit
	Key          Key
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
		id := item.translatedID(previous.Revision, translation)
		if currentIDs[id] {
			matches[item.ID] = id
		}
	}
	return matches
}

// MatchDecisions pairs a measured account with its recheck. The account keeps
// group order even when sites are discarded or two groups coalesce.
func MatchDecisions(previous, current Head) map[string]string {
	qualifying := func(h Head) map[string]bool {
		ids := map[string]bool{}
		for _, item := range h.Identities {
			if item.Kind == AuthorDecision {
				ids[item.ID] = true
			}
		}
		return ids
	}
	before, after := qualifying(previous), qualifying(current)
	matches := map[string]string{}
	for i := range min(len(previous.Decisions), len(current.Decisions)) {
		oldID := decisionIdentity(previous.Decisions[i].Sites)
		newID := decisionIdentity(current.Decisions[i].Sites)
		if before[oldID] && after[newID] {
			matches[oldID] = newID
		}
	}
	return matches
}

func (item HeadIdentity) translatedID(from string, translation Translation) string {
	if item.Kind == AuthorDecision {
		sites := slices.Clone(item.CheckedSites)
		for i, site := range sites {
			name := translation.Follow(Name{Path: site.Path, Revision: from}).Name
			if name.State != Live {
				return ""
			}
			sites[i].Path = name.Path
		}
		return decisionIdentity(sites)
	}
	key, _ := translation.TranslateKey(item.Key, from)
	if !key.Active() {
		return ""
	}
	var paths []string
	for _, name := range key.Names(translation.End) {
		paths = append(paths, name.Path)
	}
	return identity(item.Edit, paths)
}

// MeasureHead compares a checked head with the merge base of its own base.
// The callback supplies Git stdout verbatim and owns execution and timeouts.
// The classifier supplies the resolved class of each changed path.
func MeasureHead(git func(...string) ([]byte, error), base, head string, classify func(string) Class, settings Settings, accounts ...DecisionAccount) (Head, error) {
	return measureHead(git, base, head, classify, settings, nil, accounts)
}

// SurvivingHead selects previously judged identities even if newer edits push
// them below the display limit. A selected decision exposes all surviving
// paths for replacing citations when the recheck discards a site.
func SurvivingHead(git func(...string) ([]byte, error), base, head string, classify func(string) Class, settings Settings, selected map[string]bool, accounts ...DecisionAccount) (Head, error) {
	return measureHead(git, base, head, classify, settings, selected, accounts)
}

func measureHead(git func(...string) ([]byte, error), base, head string, classify func(string) Class, settings Settings, selected map[string]bool, accounts []DecisionAccount) (Head, error) {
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
	sitesByID := map[string]map[string]Site{}
	selectedDecisions := map[string]bool{}
	for _, account := range accounts {
		checked, discarded, err := checkDecisions(git, head, classify, change, eligible, account)
		if err != nil {
			return Head{}, err
		}
		result.Decisions = append(result.Decisions, checked...)
		result.Discarded = append(result.Discarded, discarded...)
		if selected != nil {
			for i, group := range account.Groups {
				if selected[decisionIdentity(group.Sites)] {
					selectedDecisions[decisionIdentity(checked[i].Sites)] = true
				}
			}
		}
		ordered := slices.Clone(checked)
		slices.SortStableFunc(ordered, func(a, b CheckedDecision) int { return cmp.Compare(a.Decision, b.Decision) })
		for _, decision := range ordered {
			sites := map[string]Site{}
			for _, site := range decision.Sites {
				if _, seen := sites[site.Path]; !seen {
					sites[site.Path] = Site{Path: site.Path, NewLine: site.Line, After: additionText(change, site.DecisionSite)}
				}
			}
			if len(sites) < settings.DecisionFiles {
				continue
			}
			id := decisionIdentity(decision.Sites)
			if _, seen := sitesByID[id]; seen {
				continue
			}
			paths := slices.Sorted(maps.Keys(sites))
			result.Identities = append(result.Identities, HeadIdentity{ID: id, Kind: AuthorDecision, Decision: decision.Decision, CheckedSites: decision.Sites, Key: headKey(head, paths)})
			sitesByID[id] = sites
			result.Candidates = append(result.Candidates, Candidate{ID: id, Kind: AuthorDecision, Decision: decision.Decision, Paths: paths, FileCount: len(paths)})
		}
	}
	if selected != nil {
		result.Candidates = slices.DeleteFunc(result.Candidates, func(c Candidate) bool { return !selectedDecisions[c.ID] })
	}
	groups := repeatedSites(change, func(path string) bool { return eligible[path] })
	for edit, sites := range groups {
		if len(sites) < settings.RepeatFiles {
			continue
		}
		paths := slices.Sorted(maps.Keys(sites))
		id := identity(edit, paths)
		sitesByID[id] = sites
		result.Identities = append(result.Identities, HeadIdentity{ID: id, Kind: RepeatedEdit, Edit: edit, Key: headKey(head, paths)})
		if selected != nil && !selected[id] {
			continue
		}
		result.Candidates = append(result.Candidates, Candidate{
			ID:        id,
			Kind:      RepeatedEdit,
			Edit:      edit,
			Paths:     paths,
			FileCount: len(paths),
		})
	}
	slices.SortFunc(result.Identities, func(a, b HeadIdentity) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(result.Candidates, func(a, b Candidate) int {
		return cmp.Or(cmp.Compare(b.FileCount, a.FileCount),
			cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Decision, b.Decision),
			cmp.Compare(a.Edit.Before, b.Edit.Before), cmp.Compare(a.Edit.After, b.Edit.After),
			slices.Compare(a.Paths, b.Paths), cmp.Compare(a.ID, b.ID))
	})
	if selected == nil && len(result.Candidates) > maxCandidates {
		result.OmittedCandidates = len(result.Candidates) - maxCandidates
		result.Candidates = result.Candidates[:maxCandidates]
	}
	count := len(result.Candidates)
	if count == 0 {
		return result, nil
	}
	equalAllowance := evidenceAllowance(count)
	var wholeAllowances []int
	if selected == nil {
		wholeAllowances = wholeHeadAllowances(result.Candidates, sitesByID, count*equalAllowance)
	}
	admitted := result.Candidates[:0]
	for index, candidate := range result.Candidates {
		candidate.Number = len(admitted) + 1
		if selected != nil && candidate.Kind == AuthorDecision {
			// Filing chooses replacements for discarded citations from every
			// surviving path and checks the bounds of the resulting draft.
			for _, path := range candidate.Paths {
				candidate.Sites = append(candidate.Sites, sitesByID[candidate.ID][path])
			}
			admitted = append(admitted, candidate)
			continue
		}
		// Keep counts and identity first, then edit text, sites and path names.
		allowance := equalAllowance
		if wholeAllowances != nil {
			allowance = wholeAllowances[index]
		} else {
			candidate.Edit.Before, candidate.OmittedBeforeBytes = fitString(candidate.Edit.Before, allowance/4)
			candidate.Edit.After, candidate.OmittedAfterBytes = fitString(candidate.Edit.After, allowance/4)
			if candidate.Kind == AuthorDecision {
				candidate.Decision, candidate.OmittedAfterBytes = fitString(candidate.Decision, allowance/4)
			}
		}
		fullPaths := candidate.Paths
		candidate = candidateEvidenceBase(candidate)
		budget := newElementBudget(allowance-headEvidenceLabelBytes, candidate)
		for i, path := range fullPaths {
			places := maxSites - len(candidate.Sites)
			if places == 0 {
				break
			}
			site := sitesByID[candidate.ID][path]
			if wholeAllowances == nil {
				var ok bool
				site, ok = fitSite(site, budget.remaining/min(places, len(fullPaths)-i))
				if !ok {
					continue
				}
			}
			if budget.admit(site) {
				candidate.Sites = append(candidate.Sites, site)
			}
		}
		if selected == nil && len(candidate.Sites) < 2 {
			result.OmittedCandidates++
			continue
		}
		candidate.OmittedSites = candidate.FileCount - len(candidate.Sites)
		for _, path := range fullPaths {
			if !budget.admit(path) {
				break
			}
			candidate.Paths = append(candidate.Paths, path)
		}
		candidate.OmittedPaths = candidate.FileCount - len(candidate.Paths)
		admitted = append(admitted, candidate)
	}
	result.Candidates = admitted
	return result, nil
}

func candidateEvidenceBase(candidate Candidate) Candidate {
	candidate.Paths = nil
	candidate.OmittedPaths = candidate.FileCount
	candidate.OmittedSites = candidate.FileCount
	return candidate
}

// Deliberate duplication: Kindling's spreadBrief uses the same whole-first
// allocation for rendered text. Share the allocation if another evidence
// format needs it. JSON charges here include the cited paths and label reserve.
func wholeHeadAllowances(candidates []Candidate, sitesByID map[string]map[string]Site, remaining int) []int {
	allowances := make([]int, len(candidates))
	for i, candidate := range candidates {
		candidate.Number = i + 1
		budget := newElementBudget(remaining-headEvidenceLabelBytes, candidateEvidenceBase(candidate))
		if budget.overdrawn() {
			return nil
		}
		// Other path names take only the space left after the cited sites.
		for _, path := range candidate.Paths[:min(maxSites, len(candidate.Paths))] {
			if !budget.admit(sitesByID[candidate.ID][path]) || !budget.admit(path) {
				return nil
			}
		}
		allowances[i] = remaining - budget.remaining
		remaining = budget.remaining
	}
	spare := remaining / len(candidates)
	for i := range allowances {
		allowances[i] += spare
	}
	return allowances
}

func fitSite(site Site, allowance int) (Site, bool) {
	if encoded, _ := json.Marshal(site); len(encoded)+1 <= allowance {
		return site, true
	}
	base := Site{
		Path:               site.Path,
		OldLine:            site.OldLine,
		NewLine:            site.NewLine,
		OmittedBeforeBytes: len(site.Before),
		OmittedAfterBytes:  len(site.After),
	}
	budget := newElementBudget(allowance-1, base)
	if budget.overdrawn() {
		return Site{}, false
	}
	// The base already paid for each empty string's two quotes.
	before, after := budget.remaining/2+2, budget.remaining/2+2
	if site.Before == "" {
		after = budget.remaining + 2
	}
	base.Before, base.OmittedBeforeBytes = fitString(site.Before, before)
	base.After, base.OmittedAfterBytes = fitString(site.After, after)
	return base, true
}

func headKey(head string, paths []string) Key {
	var names []Name
	for _, path := range paths {
		names = append(names, Name{Path: path, Revision: head})
	}
	return (Key{}).WithMembers(names)
}

// fitString keeps the longest whole-character prefix within the JSON byte
// limit. Encoding can expand bytes, so only offsets up to limit can fit.
func fitString(s string, limit int) (kept string, omittedBytes int) {
	if limit <= 2 {
		return "", len(s)
	}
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

func repeatedSites(change treeChange, eligible func(string) bool) map[Edit]map[string]Site {
	groups := map[Edit]map[string]Site{}
	for _, hunk := range change.hunks {
		if hunk.Old.Path == "" || !eligible(hunk.New.Path) {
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
	return groups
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
	return hashIdentity("", append([]string{edit.Before, edit.After}, paths...))
}

func hashIdentity(domain string, fields []string) string {
	hash := sha256.New()
	_, _ = hash.Write([]byte(domain))
	for _, value := range fields {
		_, _ = hash.Write([]byte(strconv.Quote(value)))
	}
	return hex.EncodeToString(hash.Sum(nil))
}
