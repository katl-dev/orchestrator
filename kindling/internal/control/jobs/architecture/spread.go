package architecture

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spreadissue"
	"github.com/katl-dev/orchestrator/review/spread"
)

// SpreadBrief renders the head's candidates with their possible coverage, and
// the evidence an answer may cite.
func (j *Job) SpreadBrief(ctx context.Context, o issue.Snapshot) (string, []spread.Evidence, error) {
	var b strings.Builder
	if len(o.SpreadHead.Candidates) == 0 {
		issue.WriteDiscardedSites(&b, o.SpreadHead.Discarded)
		return clipSpreadContext(b.String()), nil, nil
	}
	all, err := j.tracker.Items(ctx, time.Time{})
	if err != nil {
		return "", nil, err
	}
	corpus := spreadissue.Corpus(all, o.Issue.Number, j.trusts)
	scorer := issues.NewScorer(corpus)
	fmt.Fprintf(&b, "\n## Repeated edits and author decisions (thresholds %d and %d paths, %d candidates omitted)\n", j.cfg().Spread.RepeatFiles, j.cfg().Spread.DecisionFiles, o.SpreadHead.OmittedCandidates)
	issue.WriteDiscardedSites(&b, o.SpreadHead.Discarded)
	structure := o.SpreadHead.Structure
	if len(structure.Moves)+len(structure.Splits)+len(structure.NameEdits) > 0 {
		fmt.Fprintf(&b, "Spread uses %d remaining paths out of %d changed paths. Structural work includes %d moves, %d splits and %d paths with name substitutions.\n", len(o.SpreadHead.RemainingPaths), len(o.SpreadHead.Paths), len(structure.Moves), len(structure.Splits), len(structure.NameEdits))
		// The complete records remain in the measurement. Only show a few
		// examples here so the context cannot crowd out the actual candidates.
		const examples = 3
		for _, move := range structure.Moves[:min(examples, len(structure.Moves))] {
			fmt.Fprintf(&b, "Move %q -> %q\n", issue.TruncateBytes(move.From, 128), issue.TruncateBytes(move.To, 128))
		}
		for _, split := range structure.Splits[:min(examples, len(structure.Splits))] {
			fmt.Fprintf(&b, "Split %q into %d new paths, including", issue.TruncateBytes(split.Source, 128), len(split.Destinations))
			for _, dest := range split.Destinations[:min(examples, len(split.Destinations))] {
				fmt.Fprintf(&b, " %q", issue.TruncateBytes(dest, 128))
			}
			b.WriteByte('\n')
		}
		for _, edit := range structure.NameEdits[:min(examples, len(structure.NameEdits))] {
			fmt.Fprintf(&b, "Name substitutions in %q (%d lines)\n", issue.TruncateBytes(edit.Path, 128), edit.Lines)
		}
	}
	var evidence []spread.Evidence
	preamble := clipSpreadContext(b.String())
	b.Reset()
	b.WriteString(preamble)
	candidates := o.SpreadHead.Candidates
	remaining := spread.MaxEvidenceBytes - b.Len()
	// Keep room to identify each ranked match even if its excerpt is short.
	const minimumMatchBytes = 80
	type candidateSpace struct {
		numbers []int
		needed  int
	}
	spaces := make([]candidateSpace, len(candidates))
	spare := remaining
	for i, c := range candidates {
		numbers := spread.CoverageMatches(scorer, corpus, c.CoverageQuery(), nil, issues.MatchFloor)
		var whole strings.Builder
		writeSpreadCandidate(&whole, c, math.MaxInt)
		needed := whole.Len() + minimumMatchBytes*len(numbers)
		spaces[i] = candidateSpace{numbers: numbers, needed: needed}
		spare -= needed
	}
	// Deliberate duplication: spread.wholeHeadAllowances uses the same
	// whole-first allocation for JSON. Share the allocation if another
	// evidence format needs it. Here the charges reserve issue match labels.
	equalAllowance := remaining / len(candidates)
	for i, c := range candidates {
		space := spaces[i]
		allowance := equalAllowance
		if spare >= 0 {
			allowance = space.needed + spare/len(candidates)
		}
		start := b.Len()
		candidateBudget := allowance - minimumMatchBytes*len(space.numbers)
		e := writeSpreadCandidate(&b, c, candidateBudget)
		spreadissue.WriteMatches(&b, corpus, space.numbers, &e, allowance-(b.Len()-start))
		evidence = append(evidence, e)
	}
	return b.String(), evidence, nil
}

func writeSpreadCandidate(b *strings.Builder, c spread.Candidate, allowance int) spread.Evidence {
	e, labels := c.Citations()
	// Re-render long excerpts as needed. Keep the identifiers and line
	// locations even when the surrounding text needs clipping.
	var block strings.Builder
	render := func(width int) {
		block.Reset()
		clip := func(text string, omitted int) (string, int) {
			if len(text) <= width {
				return text, omitted
			}
			prefix := strings.TrimSuffix(issue.TruncateBytes(text, width), "…")
			return prefix, omitted + len(text) - len(prefix)
		}
		display := c
		display.Decision, display.OmittedAfterBytes = clip(c.Decision, c.OmittedAfterBytes)
		display.Edit.Before, display.OmittedBeforeBytes = clip(c.Edit.Before, c.OmittedBeforeBytes)
		display.Edit.After, display.OmittedAfterBytes = clip(c.Edit.After, display.OmittedAfterBytes)
		fmt.Fprintf(&block, "\nSpread candidate %d, identifier %s, %d paths (%d sites omitted). %s",
			c.Number, c.ID, c.FileCount, c.OmittedSites, issue.SpreadDescription(display, width))
		writeOmittedBytes(&block, display.OmittedBeforeBytes, display.OmittedAfterBytes)
		block.WriteByte('\n')
		for i, site := range c.Sites {
			before, omittedBefore := clip(site.Before, site.OmittedBeforeBytes)
			after, omittedAfter := clip(site.After, site.OmittedAfterBytes)
			fmt.Fprintf(&block, "Evidence %s at %s (old line %d, new line %d): %s -> %s",
				labels[i], issue.QuoteSpread(issue.TruncateBytes(site.Path, max(256, width))), site.OldLine, site.NewLine, issue.QuoteSpread(before), issue.QuoteSpread(after))
			writeOmittedBytes(&block, omittedBefore, omittedAfter)
			block.WriteByte('\n')
		}
	}
	for width := spread.MaxEvidenceBytes; width > 0; width /= 2 {
		render(width)
		if block.Len() <= allowance {
			break
		}
		if width == 1 {
			// With at most five sites and a fixed-size candidate ID, the
			// labels and bounded paths fit even without any excerpt text.
			render(0)
		}
	}
	b.WriteString(block.String())
	return e
}

func writeOmittedBytes(b *strings.Builder, before, after int) {
	if before+after > 0 {
		fmt.Fprintf(b, " (%d before bytes, %d after bytes omitted)", before, after)
	}
}

func clipSpreadContext(context string) string {
	const limit = spread.MaxEvidenceBytes / 8
	if len(context) <= limit {
		return context
	}
	const notice = "\nAdditional spread context omitted.\n"
	return issue.TruncateBytes(context, limit-len(notice)-len("…")) + notice
}

const unitContextText = "\n## Units gaining code files\n\nThis change adds code files to units that already qualified in the latest default-branch window. Consider whether each new file extends the same obligation. The rows are context for the candidates above. They are not candidates, need no answer and cannot be cited. An issue number is the one recorded for the row at that window.\n"

// unitContext annotates a review that is already due. Whatever makes the
// window's rows unavailable only omits the note.
func (j *Job) unitContext(o issue.Snapshot, rendered int) string {
	if len(o.SpreadHead.Structure.Creations) == 0 {
		return ""
	}
	end, units, issueOf, found, err := j.rows()
	if err != nil {
		j.log.Warn("read unit context", "pr", o.PR.Number, "err", err)
		return ""
	}
	if !found {
		return ""
	}
	note, ok := spread.NewUnitNote(end, units, o.SpreadHead, issueOf, rendered, len(unitContextText)+1)
	if !ok {
		return ""
	}
	data, _ := json.Marshal(note)
	return unitContextText + string(data) + "\n"
}
