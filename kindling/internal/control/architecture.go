package control

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// A report can be reused on a later head while the cited code survives.
// Callers and design citations are supplementary, so omit any that moved
// beyond what the patch can trace.
func (s *Kindling) carryScoutReport(ctx context.Context, report *issue.ScoutReport, head string) (*issue.ScoutReport, error) {
	paths := map[string]bool{}
	for _, c := range report.Candidates {
		paths[c.Added.Path] = true
		for _, site := range c.Sites {
			paths[site.At.Path] = true
			for _, at := range site.Callers {
				paths[at.Path] = true
			}
		}
		for _, at := range c.Designs {
			paths[at.Path] = true
		}
	}
	if len(paths) > 0 && !s.ws.HasCommit(ctx, report.Head) {
		return nil, nil
	}
	shifts, err := s.ws.LineChanges(ctx, report.Head, head, slices.Sorted(maps.Keys(paths)))
	if err != nil {
		return nil, err
	}
	carried := *report
	carried.Head = head
	carried.Candidates = slices.Clone(report.Candidates)
	for i, c := range carried.Candidates {
		var ok bool
		c.Added, ok = answers.CurrentRange(shifts, c.Added)
		if !ok {
			return nil, nil
		}
		c.Sites = slices.Clone(c.Sites)
		for j, site := range c.Sites {
			site.At, ok = answers.CurrentRange(shifts, site.At)
			if !ok {
				return nil, nil
			}
			site.Callers = answers.CurrentLocations(shifts, site.Callers)
			c.Sites[j] = site
		}
		c.Designs = answers.CurrentLocations(shifts, c.Designs)
		carried.Candidates[i] = c
	}
	return &carried, nil
}

type architectureFollowUp struct {
	draft    issue.Draft
	instance ledger.Instance
	head     string
}

// architectureFollowUps takes the last judgment about each added line, even
// when it says to leave the sites apart. Moving a line within the file keeps
// its decision. An author report settles earlier consolidations only.
func architectureFollowUps(attempts []ledger.Attempt, head string, scope time.Time, linesAt func(rev, path string) ([]string, error)) ([]architectureFollowUp, error) {
	type blob struct{ head, path string }
	read := map[blob][]string{}
	lines := func(rev, path string) ([]string, error) {
		key := blob{rev, path}
		if contents, ok := read[key]; ok {
			return contents, nil
		}
		contents, err := linesAt(rev, path)
		read[key] = contents
		return contents, err
	}

	seen := map[string]bool{}
	unverified := map[string]bool{}
	consolidated := map[string]bool{}
	var followUps []architectureFollowUp
	for _, a := range slices.Backward(attempts) {
		if !a.PlanStarted.Equal(scope) {
			continue
		}
		if a.Role == config.RoleImplementer && a.Outcome == ledger.OutcomeDone {
			for _, id := range a.Consolidated {
				consolidated[id] = true
			}
		}
		if !a.ArchJudgment() {
			continue
		}
		for i, in := range slices.Backward(a.Instances) {
			path, line := in.Added.Path, in.Added.Line
			if unverified[path] {
				continue
			}
			var lineText string
			if i < len(a.JudgedLines) {
				lineText = a.JudgedLines[i]
			} else {
				atJudgment, err := lines(a.Head, path)
				if err != nil {
					return nil, err
				}
				if line < 1 || line > len(atJudgment) {
					// Without the old line, an earlier decision in this file
					// could have been superseded by this one.
					unverified[path] = true
					continue
				}
				lineText = strings.TrimSpace(atJudgment[line-1])
			}
			key := path + "\x00" + lineText
			if lineText == "" || seen[key] {
				continue
			}
			seen[key] = true
			if in.Decision != ledger.DecisionConsolidate && in.Decision != ledger.DecisionIssue {
				continue
			}
			d := architectureDraft(key, a.Head, in)
			if in.Decision == ledger.DecisionConsolidate && consolidated[d.Key] {
				continue
			}
			atHead, err := lines(head, path)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(atHead, func(s string) bool { return strings.TrimSpace(s) == lineText }) {
				followUps = append(followUps, architectureFollowUp{draft: d, instance: in, head: a.Head})
			}
		}
	}
	slices.Reverse(followUps)
	return followUps, nil
}

func architectureDraft(key, head string, in ledger.Instance) issue.Draft {
	sum := sha256.Sum256([]byte(key + "\x00" + in.What))
	clean := func(text string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, text)
	}
	what := clean(in.What)
	title := ledger.OneLine(what, 120)
	if title == "" {
		title = "Consolidate a duplicated responsibility"
		what = title
	}
	// The match comment keeps only the Done-when. Put the locations there so
	// the issue that stands for this draft gets the full list of sites.
	criterion := fmt.Sprintf("%s One implementation serves the sites at %s and %s (as of %s).",
		issue.DoneWhenHeading, issue.Located(in.Added), issue.Locations(in.Existing), issue.ShortSHA(head))
	// Leave room for filing's note, origin marker and fixed body text. Give
	// each evidence field space so a long divergence cannot crowd out cost.
	evidenceBytes := max(0, (issue.MaxDraftBody-len(issue.Neutralise(criterion)))/4-len("…"))
	evidence := func(text string) string {
		return issue.TruncateBytes(issue.Neutralise(strings.Join(strings.Fields(clean(text)), " ")), evidenceBytes)
	}
	body := fmt.Sprintf("The architectural review identified %s (%s, %s risk).\n\nDivergence: %s\n\nCost: %s\n\nReason: %s\n\n%s",
		evidence(what), in.Relation, in.Risk, evidence(in.Divergence), evidence(in.Cost), evidence(in.Reason), criterion)
	return issue.Draft{
		Key: fmt.Sprintf("architecture-%x", sum[:6]), Title: title, Body: body, Kind: issue.DraftTask,
		KindlingChange: answers.MentionsKindling(title, body),
		Areas:          []string{}, After: []int{}, BlockedBy: []int{}, Blocks: []int{},
	}
}

// architectureRevision syncs branches once and fetches the PR ref if needed
// while the PR head is missing. The head brings its ancestors with it, and a
// rewritten head missing from the mirror is on neither ref we fetch.
func (s *Kindling) architectureRevision(ctx context.Context, o issue.Snapshot, rev string, synced *bool) (bool, error) {
	found := s.ws.HasCommit(ctx, rev)
	head := o.PR.Head.SHA
	if !found && !*synced && !s.ws.HasCommit(ctx, head) {
		if err := s.ws.Sync(ctx); err != nil {
			return false, err
		}
		*synced = true
		if !s.ws.HasCommit(ctx, head) {
			// Fetching the PR ref is safe to repeat. Check the pinned
			// revision below in case the observed head has changed.
			ref := fmt.Sprintf("refs/pull/%d/head", o.PR.Number)
			if _, err := s.ws.Git(ctx, s.ws.Mirror(), nil, "fetch", "--no-write-fetch-head", "origin", ref); err != nil {
				return false, err
			}
		}
		found = s.ws.HasCommit(ctx, rev)
	}
	if !found && rev == head {
		return false, fmt.Errorf("PR head %s is missing after fetching PR #%d", rev, o.PR.Number)
	}
	if !found {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	return found, nil
}

func (s *Kindling) architectureFollowUpsForHead(ctx context.Context, o issue.Snapshot) ([]architectureFollowUp, error) {
	head := o.PR.Head.SHA
	synced := false
	available := map[string]bool{}
	return architectureFollowUps(o.Ledger.Attempts, head, o.PlanScope(), func(rev, path string) ([]string, error) {
		if _, checked := available[rev]; !checked {
			found, err := s.architectureRevision(ctx, o, rev, &synced)
			if err != nil {
				return nil, err
			}
			available[rev] = found
			if !found {
				s.log.Warn("cannot recover architectural judgment's added lines", "issue", o.Issue.Number, "head", rev)
			}
		}
		if !available[rev] {
			return nil, nil
		}
		lines, _, err := s.ws.BlobLines(ctx, rev, path)
		return lines, err
	})
}

// PreviewArchitectureDrafts is what merging the head would file from its
// architectural judgments, for a review to count.
func (s *Kindling) PreviewArchitectureDrafts(ctx context.Context, o *issue.Snapshot) ([]issue.Draft, error) {
	return s.architectureDraftsForHead(ctx, o, new(spreadFiling))
}

// architectureDraftsForHead previews the drafts while reviewing and selects
// the same surviving judgments at merge. It records in filing what filing the
// spread drafts needs.
func (s *Kindling) architectureDraftsForHead(ctx context.Context, o *issue.Snapshot, filing *spreadFiling) ([]issue.Draft, error) {
	followUps, err := s.architectureFollowUpsForHead(ctx, *o)
	if err != nil {
		return nil, err
	}
	duplicates := make([]issue.Draft, 0, len(followUps))
	for _, f := range followUps {
		duplicates = append(duplicates, f.draft)
	}
	spreadDrafts, err := s.spreadDraftsForHead(ctx, o, filing, duplicates)
	if err != nil {
		return nil, err
	}
	if o.PR.Merged {
		// Existing author and review drafts have their usual allocation. A
		// spread correction that cannot fit is reported without blocking closure.
		remaining := max(0, s.config().Limits.FiledDrafts-len(o.FollowUps)-len(reviewFollowUps(*o))-len(duplicates))
		if remaining < len(spreadDrafts) {
			for _, d := range spreadDrafts[remaining:] {
				filing.spreadUnfiled = append(filing.spreadUnfiled, d.Key+": filing limit")
			}
			spreadDrafts = spreadDrafts[:remaining]
		}
	}
	return append(duplicates, spreadDrafts...), nil
}
