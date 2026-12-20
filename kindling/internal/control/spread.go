package control

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func (s *Kindling) measureSpread(ctx context.Context, o observed, selected map[string]bool) (spread.Head, error) {
	cfg := s.config()
	if len(cfg.Architecture.Code) == 0 && len(cfg.Architecture.Tests) == 0 {
		return spread.Head{}, nil
	}
	base, head := s.defaultRef(), o.pr.Head.SHA
	if o.pr.Base.Ref != "" {
		base = "origin/" + o.pr.Base.Ref
	}
	if o.pr.Merged && o.pr.MergeCommitSHA != "" {
		// A squash's first parent excludes work already on the base.
		head = o.pr.MergeCommitSHA
		base = head + "^"
	}
	if o.pr.Merged && !s.ws.hasCommit(ctx, head) {
		if err := s.ws.sync(ctx); err != nil {
			return spread.Head{}, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		return s.ws.gitOutput(ctx, s.ws.mirror(), "", nil, args...)
	}
	if selected != nil {
		return spread.SurvivingHead(git, base, head, cfg.Architecture.Classify, cfg.Spread, selected)
	}
	return spread.MeasureHead(git, base, head, cfg.Architecture.Classify, cfg.Spread)
}

// Earlier attempts settle identities even when the lines move. A wider search
// is an intermediate result and cannot settle spread candidates.
func pendingSpread(head spread.Head, attempts []Attempt, pr int) spread.Head {
	settled := map[string]bool{}
	for _, a := range attempts {
		if a.PR != pr || a.Outcome == outcomeMore {
			continue
		}
		for _, c := range a.SpreadCandidates {
			settled[c.ID] = true
		}
	}
	head.Candidates = slices.DeleteFunc(head.Candidates, func(c spread.Candidate) bool { return settled[c.ID] })
	return head
}

func (s *Kindling) spreadBrief(ctx context.Context, o observed) (string, []spread.Evidence, error) {
	if len(o.spreadHead.Candidates) == 0 {
		return "", nil, nil
	}
	all, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		return "", nil, err
	}
	corpus := s.spreadCorpus(all, o.issue.Number)
	scorer := issues.NewScorer(corpus)
	var b strings.Builder
	fmt.Fprintf(&b, "\n## Repeated edits (threshold %d paths, %d candidates omitted)\n", s.config().Spread.RepeatFiles, o.spreadHead.OmittedCandidates)
	structure := o.spreadHead.Structure
	if len(structure.Moves)+len(structure.Splits)+len(structure.NameEdits) > 0 {
		fmt.Fprintf(&b, "Spread uses %d remaining paths out of %d changed paths. Structural work includes %d moves, %d splits and %d paths with name substitutions.\n", len(o.spreadHead.RemainingPaths), len(o.spreadHead.Paths), len(structure.Moves), len(structure.Splits), len(structure.NameEdits))
		// The complete records remain in the measurement. Only show a few
		// examples here so the context cannot crowd out the actual candidates.
		const examples = 3
		for _, move := range structure.Moves[:min(examples, len(structure.Moves))] {
			fmt.Fprintf(&b, "Move %q -> %q\n", truncateBytes(move.From, 128), truncateBytes(move.To, 128))
		}
		for _, split := range structure.Splits[:min(examples, len(structure.Splits))] {
			fmt.Fprintf(&b, "Split %q into %d new paths, including", truncateBytes(split.Source, 128), len(split.Destinations))
			for _, dest := range split.Destinations[:min(examples, len(split.Destinations))] {
				fmt.Fprintf(&b, " %q", truncateBytes(dest, 128))
			}
			b.WriteByte('\n')
		}
		for _, edit := range structure.NameEdits[:min(examples, len(structure.NameEdits))] {
			fmt.Fprintf(&b, "Name substitutions in %q (%d lines)\n", truncateBytes(edit.Path, 128), edit.Lines)
		}
	}
	var evidence []spread.Evidence
	for _, c := range o.spreadHead.Candidates {
		fmt.Fprintf(&b, "\nSpread candidate %d, identifier %s, %d paths (%d sites omitted). Edit %q -> %q\n", c.Number, c.ID, c.FileCount, c.OmittedSites, truncateBytes(c.Edit.Before, 1024), truncateBytes(c.Edit.After, 1024))
		e := spread.Evidence{ID: c.ID, Sites: map[string]string{}, Matches: map[int]bool{}}
		for i, site := range c.Sites {
			id := strconv.Itoa(i + 1)
			e.Sites[id] = site.Path
			fmt.Fprintf(&b, "Evidence %s at %s (old line %d, new line %d): %q -> %q\n", id, site.Path, site.OldLine, site.NewLine, site.Before, site.After)
		}
		query := issues.Text{Title: "Repeated edit " + c.Edit.Before + " " + c.Edit.After, Body: strings.Join(c.Paths, " ")}
		writeSpreadMatches(&b, scorer, corpus, query, &e)
		evidence = append(evidence, e)
	}
	return b.String(), evidence, nil
}

func (s *Kindling) spreadCorpus(all []github.Issue, exclude int) map[int]issues.Text {
	corpus := map[int]issues.Text{}
	for _, i := range all {
		if i.State == "open" && i.PullRequest == nil && i.Number != exclude && s.trusts(i.User.Login) && !isEpic(i) {
			corpus[i.Number] = issueText(i)
		}
	}
	return corpus
}

func writeSpreadMatches(b *strings.Builder, scorer *issues.Scorer, corpus map[int]issues.Text, query issues.Text, e *spread.Evidence) {
	for _, match := range scorer.Rank(query, -1) {
		if match.Score < issues.MatchFloor || len(e.Matches) >= 5 {
			break
		}
		e.Matches[match.Number] = true
		t := corpus[match.Number]
		fmt.Fprintf(b, "Possible coverage #%d: %s\n%s\n", match.Number, t.Title, truncateBytes(t.Body, 2000))
	}
}

func spreadKey(a roles.SpreadAnswer, pr int) string {
	return spreadReviewKey(a, strconv.Itoa(pr))
}

func spreadReviewKey(a roles.SpreadAnswer, identity string) string {
	var keys []string
	for _, c := range a.Candidates {
		keys = append(keys, c.Candidate)
	}
	slices.Sort(keys)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s", identity, strings.Join(keys, ","))))
	return fmt.Sprintf("spread-%x", sum[:12])
}

func spreadPaths(a roles.SpreadAnswer, candidates []spread.Candidate) []string {
	var paths []string
	for _, citation := range a.Candidates {
		for _, c := range candidates {
			if c.ID == citation.Candidate {
				paths = append(paths, c.Paths...)
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func spreadDraft(a roles.SpreadAnswer, candidates []spread.Candidate, pr int) (draft, error) {
	var evidence strings.Builder
	for _, citation := range a.Candidates {
		for _, c := range candidates {
			if c.ID != citation.Candidate {
				continue
			}
			fmt.Fprintf(&evidence, "\n- %q to %q across %d files\n", c.Edit.Before, c.Edit.After, c.FileCount)
			for _, id := range citation.Evidence {
				index, err := strconv.Atoi(id)
				if err == nil && index >= 1 && index <= len(c.Sites) {
					site := c.Sites[index-1]
					fmt.Fprintf(&evidence, "  - %s:%d: %q to %q\n", site.Path, site.NewLine, site.Before, site.After)
				}
			}
		}
	}
	paths := spreadPaths(a, candidates)
	return renderSpreadDraft(a, spreadKey(a, pr), fmt.Sprintf("Repeated-edit evidence:%s\nAffected paths: %s", evidence.String(), strings.Join(paths, ", ")))
}

func renderSpreadDraft(a roles.SpreadAnswer, key, evidence string) (draft, error) {
	c := a.Correction
	body := fmt.Sprintf("%s\n\nObligation: %s\n\nNext edit: %s\n\nCost: %s\n\nReason: %s\n\n%s",
		evidence, a.Obligation, a.NextEdit, a.Cost, a.Reason, c.Change)
	if c.PlanningReason != "" {
		body += "\n\nPlanning: " + c.PlanningReason
	}
	prefix := field.Neutralise(body) + "\n\n"
	body = prefix + doneWhenHeading + " " + field.Neutralise(c.Acceptance)
	sectionPrefix, _, ok := issues.SectionWithPrefix(body, doneWhenName)
	title := field.Neutralise(c.Title)
	_, titleErr := field.NewLine(title, field.LineCap)
	_, bodyErr := field.NewProse(body, field.ProseCap)
	if len(body) > maxDraftBody || titleErr != nil || bodyErr != nil || !ok || sectionPrefix != prefix {
		return draft{}, fmt.Errorf("rendered correction exceeds the draft bounds or lacks the acceptance section")
	}
	return draft{
		Key: key, Title: title, Body: body, Kind: c.Kind,
		KindlingChange: mentionsKindling(c.Title, body), NoPlan: c.Planning == "direct",
	}, nil
}

func writeSpreadAnswers(b *strings.Builder, a Attempt) {
	if len(a.SpreadAnswers) == 0 {
		return
	}
	fmt.Fprintf(b, "\nRepeated-edit answers on %s:\n", shortSHA(a.Head))
	for _, c := range a.SpreadCandidates {
		fmt.Fprintf(b, "\n- %s, %d paths, %q to %q\n", c.ID, c.FileCount,
			truncateBytes(c.Edit.Before, 256), truncateBytes(c.Edit.After, 256))
		for i, site := range c.Sites {
			fmt.Fprintf(b, "  - Evidence %d: %s:%d\n", i+1, site.Path, site.NewLine)
		}
	}
	for _, answer := range a.SpreadAnswers {
		data, _ := json.MarshalIndent(answer, "", "  ")
		fmt.Fprintf(b, "\nAnswer %s:\n%s\n", spreadKey(answer, a.PR), data)
	}
}

type spreadBinding struct {
	Key          string
	DuplicateKey string
	Issue        int
	Paths        []string
}

func (s *Kindling) spreadDraftsForHead(ctx context.Context, o *observed, duplicates []draft) ([]draft, error) {
	selected := map[string]bool{}
	for _, a := range o.ledger.Attempts {
		if a.PR != o.pr.Number || !a.archJudgment() {
			continue
		}
		for _, answer := range a.SpreadAnswers {
			if answer.Decision == "issue" {
				for _, c := range answer.Candidates {
					selected[c.Candidate] = true
				}
			}
		}
	}
	if len(selected) == 0 {
		return nil, nil
	}
	head, err := s.measureSpread(ctx, *o, selected)
	if err != nil {
		return nil, err
	}
	surviving := map[string]bool{}
	for _, c := range head.Candidates {
		surviving[c.ID] = true
	}
	corpus := map[int]issues.Text{}
	for i, duplicate := range duplicates {
		corpus[i+1] = issues.Text{Title: duplicate.Title, Body: duplicate.Body}
	}
	var drafts []draft
	for _, a := range o.ledger.Attempts {
		if a.PR != o.pr.Number || !a.archJudgment() {
			continue
		}
		for _, answer := range a.SpreadAnswers {
			if answer.Decision != "issue" {
				continue
			}
			key := spreadKey(answer, o.pr.Number)
			answer.Candidates = slices.Clone(answer.Candidates)
			answer.Candidates = slices.DeleteFunc(answer.Candidates, func(c roles.SpreadCitation) bool { return !surviving[c.Candidate] })
			if len(answer.Candidates) == 0 {
				continue
			}
			paths := spreadPaths(answer, a.SpreadCandidates)
			if answer.CoveredBy != nil {
				// Recheck coverage at merge. Closed coverage awaits fresh evidence.
				issue, problem, err := s.openIssueByNumber(ctx, *answer.CoveredBy)
				if err != nil {
					return nil, err
				}
				if problem == "" && s.trusts(issue.User.Login) && !isEpic(issue) {
					o.spreadBindings = append(o.spreadBindings, spreadBinding{Key: key, Issue: *answer.CoveredBy, Paths: paths})
				} else if o.pr.Merged {
					o.spreadUnfiled = append(o.spreadUnfiled, fmt.Sprintf("%s: coverage #%d is no longer admitted open work", key, *answer.CoveredBy))
				}
				continue
			}
			d, err := spreadDraft(answer, a.SpreadCandidates, o.pr.Number)
			if err != nil {
				return nil, err
			}
			// Keep the duplicate finding when its draft covers the same correction.
			d.Key = key
			if match, matched := issues.Duplicate(issues.Text{Title: d.Title, Body: d.Body}, corpus, func(int) bool { return true }); matched {
				o.spreadBindings = append(o.spreadBindings, spreadBinding{Key: key, DuplicateKey: duplicates[match.Number-1].Key, Paths: paths})
				continue
			}
			drafts = append(drafts, d)
			o.spreadBindings = append(o.spreadBindings, spreadBinding{Key: key, Paths: paths})
		}
	}
	return drafts, nil
}
