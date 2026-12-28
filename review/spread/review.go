package spread

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

const ReviewEvidenceFile = "spread-evidence.json"

// WindowReviewCandidate joins the selected key and its prior disposition to
// the examples from the same pinned window read.
type WindowReviewCandidate struct {
	ID       string
	Key      Key
	Previous Disposition
	Evidence WindowEvidence
	Related  []int
}

// ReviewEvidence renders the measured portion of a role's inputs. Head and
// window inputs are exclusive. The corpus contains only admitted open issues.
type ReviewEvidence struct {
	Head     *Head
	Window   []WindowReviewCandidate
	End      string
	Settings Settings
	Deferred int
}

type reviewEvidenceFile struct {
	End               string
	Window            bool
	WindowSize        int `json:",omitempty"`
	Deferred          int `json:",omitempty"`
	RepeatFiles       int `json:",omitempty"`
	DecisionFiles     int `json:",omitempty"`
	OmittedCandidates int `json:",omitempty"`
	Candidates        []reviewRow
}

type reviewRow struct {
	ID       string
	Head     *Candidate      `json:",omitempty"`
	SiteIDs  []string        `json:",omitempty"`
	Key      *Key            `json:",omitempty"`
	Previous *Disposition    `json:",omitempty"`
	Window   *WindowEvidence `json:",omitempty"`
	Coverage []reviewMatch   `json:",omitempty"`
}

type reviewMatch struct {
	Number  int
	Excerpt string `json:",omitempty"`
	Omitted int    `json:",omitempty"`
}

// Citations returns the typed facts for the displayed head sites and their
// labels in display order.
func (c Candidate) Citations() (Evidence, []string) {
	evidence := Evidence{ID: c.ID, Sites: make(map[string]string, len(c.Sites))}
	var ids []string
	for i, site := range c.Sites {
		id := strconv.Itoa(i + 1)
		evidence.Sites[id] = site.Path
		ids = append(ids, id)
	}
	return evidence, ids
}

// Citations returns the typed facts for the displayed window examples. The
// caller supplies the candidate ID and measure when building the review.
func (e WindowEvidence) Citations() Evidence {
	evidence := Evidence{Sites: make(map[string]string), WindowSites: make(map[string]roles.SpreadEvidenceSite)}
	for _, change := range e.Changes {
		evidence.Sites[change.ID] = change.Commit
		for _, path := range change.Paths {
			evidence.WindowSites[path.ID] = path.Citation(change.Commit)
		}
	}
	return evidence
}

// Render returns a bounded evidence file and the citation context derived
// from its displayed sites and matches.
func (r ReviewEvidence) Render(corpus map[int]issues.Text, matchFloor float64) ([]byte, *roles.ArchitectureContext, error) {
	document := reviewEvidenceFile{End: r.End, Window: r.Head == nil}
	context := &roles.ArchitectureContext{Window: r.Head == nil}
	scorer := issues.NewScorer(corpus)
	add := func(row reviewRow, evidence Evidence, query issues.Text, related []int) {
		evidence.Matches = make(map[int]bool)
		offer := func(number int) {
			if _, ok := corpus[number]; ok && !evidence.Matches[number] && len(row.Coverage) < 5 {
				evidence.Matches[number] = true
				row.Coverage = append(row.Coverage, reviewMatch{Number: number})
			}
		}
		for _, number := range related {
			offer(number)
		}
		for _, match := range scorer.Rank(query, -1) {
			if match.Score < matchFloor || len(row.Coverage) == 5 {
				break
			}
			offer(match.Number)
		}
		context.Candidates = append(context.Candidates, evidence)
		document.Candidates = append(document.Candidates, row)
	}
	if r.Head != nil {
		if len(r.Window) != 0 || r.Head.Revision != r.End {
			return nil, nil, errors.New("spread evidence must describe the pinned head or a window")
		}
		document.RepeatFiles, document.DecisionFiles = r.Settings.RepeatFiles, r.Settings.DecisionFiles
		document.OmittedCandidates = r.Head.OmittedCandidates
		for _, candidate := range r.Head.Candidates {
			evidence, ids := candidate.Citations()
			row := reviewRow{ID: candidate.ID, Head: &candidate, SiteIDs: ids}
			query := issues.Text{Title: "Repeated edit " + candidate.Edit.Before + " " + candidate.Edit.After, Body: strings.Join(candidate.Paths, " ")}
			if candidate.Kind == AuthorDecision {
				query.Title = candidate.Decision
			}
			add(row, evidence, query, nil)
		}
	} else {
		document.WindowSize, document.Deferred = r.Settings.Window, r.Deferred
		for _, selected := range r.Window {
			key, previous := selected.Key, selected.Previous
			key.Members = "" // Member paths are shown with counts in the measured evidence.
			previous.Reason, _ = fitString(previous.Reason, 256)
			row := reviewRow{ID: selected.ID, Key: &key, Previous: &previous, Window: &selected.Evidence}
			evidence := selected.Evidence.Citations()
			evidence.ID, evidence.Measure = selected.ID, key.Measure
			var paths []string
			for _, name := range selected.Key.Names(r.End) {
				paths = append(paths, name.Path)
			}
			query := issues.Text{Title: fmt.Sprintf("%s %s spread", key.Measure, key.Class), Body: strings.Join(paths, " ")}
			add(row, evidence, query, selected.Related)
		}
	}
	if err := context.Validate(); err != nil {
		return nil, nil, err
	}
	if len(document.Candidates) == 0 {
		return nil, context, nil
	}
	data, err := document.render(corpus)
	return data, context, err
}

func (document reviewEvidenceFile) render(corpus map[int]issues.Text) ([]byte, error) {
	rows := document.Candidates
	document.Candidates = nil
	header, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	document.Candidates = rows
	// Counts, citation identifiers and issue numbers take precedence over
	// source and issue excerpts.
	equal := (MaxEvidenceBytes-len(header))/len(rows) - 1
	base, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	balanced := document.Window || len(base) > MaxEvidenceBytes
	if balanced {
		for i, row := range rows {
			fitted, err := row.fit(equal)
			if err != nil {
				return nil, err
			}
			rows[i] = fitted
		}
	}
	var count int
	for _, row := range rows {
		count += len(row.Coverage)
	}
	for i, row := range rows {
		if len(row.Coverage) == 0 {
			continue
		}
		allowance := (MaxEvidenceBytes - len(base)) / count
		if balanced {
			encoded, err := json.Marshal(row)
			if err != nil {
				return nil, err
			}
			allowance = (equal - len(encoded)) / len(row.Coverage)
		}
		for j, match := range row.Coverage {
			rows[i].Coverage[j] = match.withExcerpt(corpus[match.Number], allowance)
		}
	}
	data, err := json.Marshal(document)
	if len(data) > MaxEvidenceBytes {
		return nil, errors.New("spread review evidence exceeds its byte budget")
	}
	return data, err
}

func (m reviewMatch) withExcerpt(text issues.Text, allowance int) reviewMatch {
	excerpt := text.Title + "\n" + text.Body
	// Reserve the keys and the largest possible omission count. The
	// quoted excerpt itself is budgeted by fitString.
	overhead := len(`,"Excerpt":,"Omitted":`) + len(strconv.Itoa(len(excerpt)))
	kept, omitted := fitString(excerpt, min(2048, allowance-overhead))
	if kept != "" {
		m.Excerpt, m.Omitted = kept, omitted
	}
	return m
}

func (row reviewRow) fit(allowance int) (reviewRow, error) {
	for excerpt := MaxEvidenceBytes; ; excerpt /= 2 {
		preview := row
		if excerpt != MaxEvidenceBytes {
			if row.Head != nil {
				head := *row.Head
				head.Paths = nil
				head.OmittedPaths = head.FileCount
				head.Edit.Before, head.OmittedBeforeBytes = fitReviewText(head.Edit.Before, head.OmittedBeforeBytes, excerpt)
				if head.Kind == AuthorDecision {
					head.Decision, head.OmittedAfterBytes = fitReviewText(head.Decision, head.OmittedAfterBytes, excerpt)
				} else {
					head.Edit.After, head.OmittedAfterBytes = fitReviewText(head.Edit.After, head.OmittedAfterBytes, excerpt)
				}
				head.Sites = slices.Clone(head.Sites)
				for i := range head.Sites {
					site := &head.Sites[i]
					site.Before, site.OmittedBeforeBytes = fitReviewText(site.Before, site.OmittedBeforeBytes, excerpt)
					site.After, site.OmittedAfterBytes = fitReviewText(site.After, site.OmittedAfterBytes, excerpt)
				}
				preview.Head = &head
			} else {
				window := *row.Window
				window.Changes = slices.Clone(window.Changes)
				for i := range window.Changes {
					change := &window.Changes[i]
					change.Paths = slices.Clone(change.Paths)
					for j := range change.Paths {
						path := &change.Paths[j]
						path.AuthorChoice, _ = fitString(path.AuthorChoice, excerpt)
						path.HunkEvidence = fitReviewHunk(path.HunkEvidence, excerpt)
						if path.LastHunk != nil {
							last := fitReviewHunk(*path.LastHunk, excerpt)
							path.LastHunk = &last
						}
					}
				}
				preview.Window = &window
			}
		}
		encoded, err := json.Marshal(preview)
		if err != nil {
			return reviewRow{}, err
		}
		if len(encoded) <= allowance {
			return preview, nil
		}
		if excerpt == 0 {
			return reviewRow{}, errors.New("spread evidence identifiers exceed the candidate byte budget")
		}
	}
}

func fitReviewText(text string, omitted, limit int) (string, int) {
	kept, extra := fitString(text, limit)
	return kept, omitted + extra
}

func fitReviewHunk(hunk HunkEvidence, limit int) HunkEvidence {
	lines := hunk.Lines
	hunk.Lines = nil
	for _, line := range lines {
		if kept, omitted := fitString(line, limit); omitted == 0 {
			hunk.Lines = append(hunk.Lines, kept)
		} else {
			hunk.OmittedLines++
		}
	}
	return hunk
}
