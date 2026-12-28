// Package ownership verifies repairs against pinned Git trees.
package ownership

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/review/pathclass"
	"github.com/katl-dev/orchestrator/roles"
)

type RepairStatus string

const (
	RepairPassed      RepairStatus = "passed"
	RepairFailed      RepairStatus = "failed"
	RepairUnavailable RepairStatus = "unavailable"
	maxMatchLocations              = 10
)

type MatchLocation struct {
	Path string
	Line int
}

// LiteralMatches gives the total occurrence count and the first ten locations.
type LiteralMatches struct {
	Count     int
	Locations []MatchLocation
}

type RetirementSource struct {
	Retirement roles.RepairRetirement
	Matches    LiteralMatches
}

// RepairVerification records the source citations and result-tree occurrences.
// Matches is keyed by the exact literal and includes literals with zero hits.
type RepairVerification struct {
	SourceRevision, Revision string
	Status                   RepairStatus
	Source                   []RetirementSource
	Matches                  map[string]LiteralMatches
}

// VerifyOwnershipRepair checks validated evidence against two pinned revisions.
// The Git callback supplies verbatim stdout and owns execution and timeouts.
// An unreadable tree or blob yields RepairUnavailable and a diagnostic error.
func VerifyOwnershipRepair(git func(...string) ([]byte, error), repair roles.OwnershipRepair, source, revision string, classify func(string) pathclass.Class) (RepairVerification, error) {
	result := RepairVerification{SourceRevision: source, Revision: revision, Status: RepairUnavailable}
	sourceLiterals := map[string]map[string]LiteralMatches{}
	resultLiterals := map[string]LiteralMatches{repair.Definition: {}}
	for _, retirement := range repair.Retire {
		if sourceLiterals[retirement.Path] == nil {
			sourceLiterals[retirement.Path] = map[string]LiteralMatches{}
		}
		sourceLiterals[retirement.Path][retirement.Literal] = LiteralMatches{}
		resultLiterals[retirement.Literal] = LiteralMatches{}
	}
	if err := searchTree(git, source, func(path string) map[string]LiteralMatches { return sourceLiterals[path] }); err != nil {
		return result, fmt.Errorf("read repair source %s: %w", source, err)
	}
	if err := searchTree(git, revision, func(path string) map[string]LiteralMatches {
		if classify(path) == pathclass.Code {
			return resultLiterals
		}
		return nil
	}); err != nil {
		return result, fmt.Errorf("read repair result %s: %w", revision, err)
	}

	result.Matches = resultLiterals
	result.Status = RepairPassed
	owner := result.Matches[repair.Definition]
	if owner.Count != 1 || owner.Locations[0].Path != repair.OwnerPath {
		result.Status = RepairFailed
	}
	for _, retirement := range repair.Retire {
		matches := sourceLiterals[retirement.Path][retirement.Literal]
		result.Source = append(result.Source, RetirementSource{Retirement: retirement, Matches: matches})
		if matches.Count == 0 || result.Matches[retirement.Literal].Count != 0 {
			result.Status = RepairFailed
		}
	}
	return result, nil
}

func searchTree(git func(...string) ([]byte, error), revision string, selectLiterals func(string) map[string]LiteralMatches) error {
	entries, err := gitdiff.TreeEntries(git, revision)
	if err != nil {
		return err
	}
	slices.SortFunc(entries, func(a, b gitdiff.TreeEntry) int { return strings.Compare(a.Path, b.Path) })
	for _, entry := range entries {
		literals := selectLiterals(entry.Path)
		if len(literals) == 0 || !gitdiff.RegularFileMode(entry.Mode) {
			continue
		}
		blob, err := git("cat-file", "blob", entry.Object)
		if err != nil {
			return fmt.Errorf("read blob at %q: %w", entry.Path, err)
		}
		if bytes.ContainsRune(blob, 0) {
			continue
		}
		text := string(blob)
		for literal, matches := range literals {
			matches.add(entry.Path, text, literal)
			literals[literal] = matches
		}
	}
	return nil
}

func (m *LiteralMatches) add(path, text, literal string) {
	lineNumber := 0
	for line := range strings.SplitSeq(text, "\n") {
		lineNumber++
		for line != "" {
			offset := strings.Index(line, literal)
			if offset < 0 {
				break
			}
			m.Count++
			if len(m.Locations) < maxMatchLocations {
				m.Locations = append(m.Locations, MatchLocation{Path: path, Line: lineNumber})
			}
			// Advance by one byte to count overlapping occurrences as well.
			line = line[offset+1:]
		}
	}
}
