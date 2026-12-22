package spread

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/roles"
)

// CheckedSite retains the exact added text's digest independently of excerpts.
type CheckedSite struct {
	roles.DecisionSite
	Digest string
}

type CheckedDecision struct {
	Decision string
	Sites    []CheckedSite
}

// DecisionAccount is either a fresh author's locations at Revision or the
// surviving checked locations from a preceding measurement.
type DecisionAccount struct {
	Revision  string
	Groups    []CheckedDecision
	Discarded []roles.DecisionSite
}

func AuthorAccount(revision string, groups []roles.DecisionGroup) DecisionAccount {
	account := DecisionAccount{Revision: revision}
	for _, group := range groups {
		decision := CheckedDecision{Decision: group.Decision}
		for _, site := range group.Sites {
			decision.Sites = append(decision.Sites, CheckedSite{DecisionSite: site})
		}
		account.Groups = append(account.Groups, decision)
	}
	return account
}

// CaptureAuthorAccount pins the text before checks can rewrite the worktree.
func CaptureAuthorAccount(groups []roles.DecisionGroup, read func(roles.DecisionSite) string) DecisionAccount {
	account := AuthorAccount("", groups)
	for i := range account.Groups {
		group := &account.Groups[i]
		var pinned []CheckedSite
		for _, site := range group.Sites {
			text := read(site.DecisionSite)
			if strings.TrimSpace(text) == "" {
				account.Discarded = append(account.Discarded, site.DecisionSite)
				continue
			}
			site.Digest = digest(text)
			pinned = append(pinned, site)
		}
		group.Sites = pinned
	}
	return account
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func additionText(change treeChange, site roles.DecisionSite) string {
	for _, h := range change.hunks {
		if h.New.Path == site.Path {
			if line := h.new[site.Line]; line != nil && !line.removed {
				return line.text
			}
		}
	}
	return ""
}

func checkDecisions(git func(...string) ([]byte, error), head string, classify func(string) Class, change treeChange, eligible map[string]bool, account DecisionAccount) ([]CheckedDecision, []roles.DecisionSite, error) {
	var movement treeChange
	var translation Translation
	if account.Revision != head && len(account.Groups) > 0 {
		var err error
		movement, err = readTreeChange(git, account.Revision, head, classify)
		if err != nil {
			return nil, nil, err
		}
		translation = NewTranslation(head, []Change{{Parent: account.Revision, Commit: head, Structure: movement.structure}})
	}
	var checked []CheckedDecision
	discarded := slices.Clone(account.Discarded)
	for _, group := range account.Groups {
		decision := CheckedDecision{Decision: group.Decision}
		seen := map[roles.DecisionSite]bool{}
		for _, original := range group.Sites {
			site := original
			if account.Revision != head {
				name := translation.Follow(Name{Path: site.Path, Revision: account.Revision}).Name
				if name.State != Live || site.Digest == "" {
					discarded = append(discarded, original.DecisionSite)
					continue
				}
				var hunks []gitdiff.Hunk
				for _, h := range movement.hunks {
					if h.Old.Path == site.Path && h.New.Path == name.Path {
						hunks = append(hunks, h.Hunk)
					}
				}
				site.Path = name.Path
				site.Line, _, _ = gitdiff.TranslateRange(site.Line, 1, hunks)
			}
			if eligible[site.Path] {
				text := additionText(change, site.DecisionSite)
				if account.Revision != head && site.Digest != "" && digest(text) != site.Digest {
					// Only a unique matching addition in the same translated file
					// can recover a location whose line was replaced.
					site.Line = uniqueAddition(change, site.Path, site.Digest)
					text = additionText(change, site.DecisionSite)
				}
				if strings.TrimSpace(text) != "" && (site.Digest == "" || digest(text) == site.Digest) && !seen[site.DecisionSite] {
					site.Digest = digest(text)
					decision.Sites = append(decision.Sites, site)
					seen[site.DecisionSite] = true
					continue
				}
			}
			discarded = append(discarded, original.DecisionSite)
		}
		slices.SortFunc(decision.Sites, func(a, b CheckedSite) int {
			return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line))
		})
		checked = append(checked, decision)
	}
	return checked, discarded, nil
}

func uniqueAddition(change treeChange, path, want string) int {
	found := 0
	for _, h := range change.hunks {
		if h.New.Path != path {
			continue
		}
		for n, line := range h.new {
			if !line.removed && digest(line.text) == want {
				if found != 0 {
					return 0
				}
				found = n
			}
		}
	}
	return found
}

// Identity counts all cited additions per file, independent of line numbers
// and the author's wording. Repeated edits use their existing identity domain.
func decisionIdentity(sites []CheckedSite) string {
	fields := make([]string, 0, len(sites))
	for _, site := range sites {
		fields = append(fields, site.Path+"\x00"+site.Digest)
	}
	slices.Sort(fields)
	return hashIdentity("decision:", fields)
}
