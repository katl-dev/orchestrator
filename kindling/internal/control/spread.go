package control

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func (s *Kindling) measureSpread(ctx context.Context, o *observed, selected map[string]bool) (spread.Head, error) {
	cfg := s.config()
	if len(cfg.Architecture.Code) == 0 && len(cfg.Architecture.Tests) == 0 {
		return spread.Head{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if o.pr.Merged && o.pr.MergeCommitSHA == "" {
		// The list can report merged_at before supplying the squash SHA.
		// Recover it through the detail endpoint, and retry observation if
		// it is still absent. Filing from the former PR head would skip
		// the merge-time evidence check.
		pr, err := s.gh.PR(ctx, o.pr.Number)
		if err != nil {
			return spread.Head{}, err
		}
		if !pr.Merged || pr.MergeCommitSHA == "" || pr.Head.SHA != o.pr.Head.SHA {
			return spread.Head{}, fmt.Errorf("merged PR %d has no confirmed squash commit yet", o.pr.Number)
		}
		o.pr = pr
	}
	base, head := s.defaultRef(), o.pr.Head.SHA
	if o.pr.Base.Ref != "" {
		base = "origin/" + o.pr.Base.Ref
	}
	git := s.spreadGit(ctx)
	synced := false
	if o.pr.Merged && o.pr.MergeCommitSHA != "" && !s.ws.hasCommit(ctx, o.pr.MergeCommitSHA) {
		if err := s.ws.sync(ctx); err != nil {
			return spread.Head{}, err
		}
	}
	var accounts []spread.DecisionAccount
	var discarded []roles.DecisionSite
	author, rewrites := o.ledger.authorship(head, config.RoleImplementer, false)
	if author != nil && len(author.Decisions) > 0 {
		if author.DecisionAccount == nil {
			// A legacy account lacks the text captured before formatting.
			// Its coordinates alone cannot authenticate an addition.
			for _, group := range author.Decisions {
				discarded = append(discarded, group.Sites...)
			}
		} else {
			account := *author.DecisionAccount
			account.Revision = author.Head
			// Check the account at its own pinned revision before following any
			// mechanical rewrites. A discarded location cannot be revived later.
			revisions := []string{author.Head}
			for _, rewrite := range rewrites {
				revisions = append(revisions, rewrite.Head)
			}
			if o.pr.Merged || author.Head != head {
				for _, revision := range revisions {
					found, err := s.architectureRevision(ctx, *o, revision, &synced)
					if err != nil {
						return spread.Head{}, err
					}
					if !found {
						for _, group := range account.Groups {
							for _, site := range group.Sites {
								discarded = append(discarded, site.DecisionSite)
							}
						}
						account.Groups = nil
						break
					}
					measured, err := spread.MeasureHead(git, base, revision, cfg.Architecture.Classify, cfg.Spread, account)
					if err != nil {
						return spread.Head{}, err
					}
					account = spread.DecisionAccount{Revision: revision, Groups: measured.Decisions}
					discarded = append(discarded, measured.Discarded...)
				}
			}
			accounts = append(accounts, account)
		}
	}
	if o.pr.Merged {
		// A squash's first parent excludes work already on the base.
		head = o.pr.MergeCommitSHA
		base = head + "^"
	}
	var measured spread.Head
	var err error
	if selected != nil {
		measured, err = spread.SurvivingHead(git, base, head, cfg.Architecture.Classify, cfg.Spread, selected, accounts...)
	} else {
		measured, err = spread.MeasureHead(git, base, head, cfg.Architecture.Classify, cfg.Spread, accounts...)
	}
	measured.Discarded = append(discarded, measured.Discarded...)
	return measured, err
}

// Read the author's location before running the configured fix commands.
// Only ordinary files inside the worktree contribute evidence.
func captureDecisionAccount(work string, groups []roles.DecisionGroup) spread.DecisionAccount {
	root, err := os.OpenRoot(work)
	if err == nil {
		defer func() { _ = root.Close() }()
	}
	files := map[string][]string{}
	return spread.CaptureAuthorAccount(groups, func(site roles.DecisionSite) string {
		if root == nil {
			return ""
		}
		lines, seen := files[site.Path]
		if !seen {
			if stat, err := root.Lstat(site.Path); err == nil && stat.Mode().IsRegular() {
				if data, err := root.ReadFile(site.Path); err == nil {
					lines = strings.Split(string(data), "\n")
				}
			}
			files[site.Path] = lines
		}
		if site.Line < 1 || site.Line > len(lines) {
			return ""
		}
		return lines[site.Line-1]
	})
}

func (s *Kindling) spreadGit(ctx context.Context) func(...string) ([]byte, error) {
	return func(args ...string) ([]byte, error) {
		return s.ws.gitOutput(ctx, s.ws.mirror(), "", nil, args...)
	}
}

// matchSpread preserves immutable judgment keys across translated file names.
// Older ledger rows have only their original identifiers.
type spreadMatch struct {
	ids         map[string]string
	translation spread.Translation
}

func (s *Kindling) matchSpread(ctx context.Context, o observed, head spread.Head, attempt int) (spreadMatch, error) {
	a := o.ledger.Attempts[attempt]
	match := spreadMatch{ids: map[string]string{}, translation: spread.NewTranslation(head.Revision, nil)}
	if len(head.Identities) == 0 {
		return match, nil
	}
	if a.Head == head.Revision || len(a.SpreadIdentities) == 0 {
		current := map[string]bool{}
		for _, identity := range head.Identities {
			current[identity.ID] = true
		}
		for _, c := range a.SpreadCandidates {
			if current[c.ID] {
				match.ids[c.ID] = c.ID
			}
		}
		return match, nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// Follow the recorded deliveries between the judgment and PR head, then
	// compare the PR head to its squash. Comparing just the endpoints can
	// lose an exact rename when a later rewrite edits its destination.
	revisions := spreadRevisions(o.ledger.Attempts[attempt+1:], a.Head, o.pr.Head.SHA)
	if head.Revision != revisions[len(revisions)-1] {
		revisions = append(revisions, head.Revision)
	}
	synced := false
	for _, revision := range revisions {
		found, err := s.architectureRevision(ctx, o, revision, &synced)
		if err != nil {
			return spreadMatch{}, err
		}
		if !found {
			return match, nil
		}
	}
	translation, err := spread.ReadTreeTranslations(s.spreadGit(ctx), revisions[0], revisions[1:], s.config().Architecture.Classify)
	if err != nil {
		return spreadMatch{}, err
	}
	match.ids = spread.MatchHead(spread.Head{Revision: a.Head, Identities: a.SpreadIdentities}, head, translation)
	match.translation = translation
	return match, nil
}

// spreadRevisions walks delivered heads back from the current PR head.
// Mechanical rewrites identify their predecessor explicitly. An implementer
// delivery can replace the head without recording From, so use the previous
// checked delivery as its predecessor.
func spreadRevisions(attempts []Attempt, from, to string) []string {
	revisions := []string{to}
	previousDelivery := false
	for _, a := range slices.Backward(attempts) {
		if to == from {
			break
		}
		delivered := a.Head != "" && !a.Unchanged &&
			(a.Outcome == outcomeRebased || a.Outcome == outcomeRestored ||
				a.Outcome == outcomeDone && writes(a.Role))
		if previousDelivery && delivered && a.Head != to {
			to = a.Head
			revisions = append(revisions, to)
			previousDelivery = false
		}
		if a.Head != to || to == from {
			continue
		}
		if a.rewrote() && a.From != to {
			to = a.From
			revisions = append(revisions, to)
			previousDelivery = false
		} else if delivered {
			previousDelivery = true
		}
	}
	if to != from {
		revisions = append(revisions, from)
	}
	slices.Reverse(revisions)
	return revisions
}

// Earlier attempts settle identities even when the lines move. A wider search
// is an intermediate result and cannot settle spread candidates.
func (s *Kindling) pendingSpread(ctx context.Context, o observed, head spread.Head) (spread.Head, error) {
	settled := map[string]bool{}
	for i, a := range o.ledger.Attempts {
		if a.PR != o.pr.Number || a.Outcome == outcomeMore || len(a.SpreadCandidates) == 0 {
			continue
		}
		matches, err := s.matchSpread(ctx, o, head, i)
		if err != nil {
			return spread.Head{}, err
		}
		for _, id := range matches.ids {
			settled[id] = true
		}
	}
	head.Candidates = slices.DeleteFunc(head.Candidates, func(c spread.Candidate) bool { return settled[c.ID] })
	return head, nil
}

func (s *Kindling) spreadBrief(ctx context.Context, o observed) (string, []spread.Evidence, error) {
	if len(o.spreadHead.Candidates) == 0 {
		var b strings.Builder
		writeDiscardedSites(&b, o.spreadHead.Discarded)
		return b.String(), nil, nil
	}
	all, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		return "", nil, err
	}
	corpus := s.spreadCorpus(all, o.issue.Number)
	scorer := issues.NewScorer(corpus)
	var b strings.Builder
	fmt.Fprintf(&b, "\n## Repeated edits and author decisions (thresholds %d and %d paths, %d candidates omitted)\n", s.config().Spread.RepeatFiles, s.config().Spread.DecisionFiles, o.spreadHead.OmittedCandidates)
	writeDiscardedSites(&b, o.spreadHead.Discarded)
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
		fmt.Fprintf(&b, "\nSpread candidate %d, identifier %s, %d paths (%d sites omitted). %s\n", c.Number, c.ID, c.FileCount, c.OmittedSites, spreadDescription(c))
		e := spread.Evidence{ID: c.ID, Sites: map[string]string{}, Matches: map[int]bool{}}
		for i, site := range c.Sites {
			id := strconv.Itoa(i + 1)
			e.Sites[id] = site.Path
			fmt.Fprintf(&b, "Evidence %s at %s (old line %d, new line %d): %q -> %q\n", id, site.Path, site.OldLine, site.NewLine, site.Before, site.After)
		}
		query := issues.Text{Title: "Repeated edit " + c.Edit.Before + " " + c.Edit.After, Body: strings.Join(c.Paths, " ")}
		for _, identity := range o.spreadHead.Identities {
			if identity.ID == c.ID {
				var paths []string
				for _, name := range identity.Key.Names(o.spreadHead.Revision) {
					paths = append(paths, name.Path)
				}
				query.Body = strings.Join(paths, " ")
				break
			}
		}
		if c.Kind == spread.AuthorDecision {
			query.Title = c.Decision
		}
		writeSpreadMatches(&b, scorer, corpus, query, &e)
		evidence = append(evidence, e)
	}
	return b.String(), evidence, nil
}

func writeDiscardedSites(b *strings.Builder, sites []roles.DecisionSite) {
	for _, site := range sites {
		fmt.Fprintf(b, "\nDiscarded author site %s:%d (no verified remaining addition).\n", truncateBytes(site.Path, 128), site.Line)
	}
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

func spreadDescription(c spread.Candidate) string {
	if c.Kind == spread.AuthorDecision {
		return "Author decision: " + c.Decision
	}
	return fmt.Sprintf("Edit %q -> %q", truncateBytes(c.Edit.Before, 1024), truncateBytes(c.Edit.After, 1024))
}

func spreadDraft(a roles.SpreadAnswer, candidates []spread.Candidate, pr int) (draft, error) {
	var evidence strings.Builder
	for _, citation := range a.Candidates {
		for _, c := range candidates {
			if c.ID != citation.Candidate {
				continue
			}
			fmt.Fprintf(&evidence, "\n- %s across %d files\n", spreadDescription(c), c.FileCount)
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
	heading := "Repeated-edit evidence"
	if slices.ContainsFunc(candidates, func(c spread.Candidate) bool { return c.Kind == spread.AuthorDecision }) {
		heading = "Spread evidence"
	}
	return renderSpreadDraft(a, spreadKey(a, pr), fmt.Sprintf("%s:%s\nAffected paths: %s", heading, evidence.String(), strings.Join(paths, ", ")))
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
	fmt.Fprintf(b, "\nRepeated-edit answers and author decisions on %s:\n", shortSHA(a.Head))
	for _, c := range a.SpreadCandidates {
		fmt.Fprintf(b, "\n- %s, %d paths, %s\n", c.ID, c.FileCount, spreadDescription(c))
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
	Cohort       []spread.HeadIdentity
}

func (s *Kindling) spreadDraftsForHead(ctx context.Context, o *observed, duplicates []draft) ([]draft, error) {
	if o.spike() || len(o.ledger.authorDecisions(o.pr.Head.SHA)) == 0 && !slices.ContainsFunc(o.ledger.Attempts, func(a Attempt) bool {
		return a.PR == o.pr.Number && a.archJudgment() && len(a.SpreadAnswers) > 0
	}) {
		return nil, nil
	}
	head, err := s.measureSpread(ctx, o, nil)
	if err != nil {
		return nil, err
	}
	if o.pr.Merged && head.Revision != "" {
		o.spreadMerged = &spreadMerge{Revision: head.Revision, Identities: head.Identities, Decisions: head.Decisions, Discarded: head.Discarded}
		if len(head.Discarded) > 0 {
			s.log.Info("discarded author decision sites at merge", "pr", o.pr.Number, "sites", head.Discarded)
		}
	}
	identities := map[string]spread.HeadIdentity{}
	for _, identity := range head.Identities {
		identities[identity.ID] = identity
	}
	// Select judged identities from the complete measurement, even below the
	// five-candidate display cap.
	selected := map[string]bool{}
	byAttempt := map[int]spreadMatch{}
	for i, a := range o.ledger.Attempts {
		if a.PR != o.pr.Number || !a.archJudgment() || len(a.SpreadAnswers) == 0 {
			continue
		}
		matches, err := s.matchSpread(ctx, *o, head, i)
		if err != nil {
			return nil, err
		}
		byAttempt[i] = matches
		for _, answer := range a.SpreadAnswers {
			if answer.Decision == "issue" {
				for _, c := range answer.Candidates {
					if id := matches.ids[c.Candidate]; id != "" {
						selected[id] = true
					}
				}
			}
		}
	}
	if len(selected) == 0 {
		return nil, nil
	}
	survivingHead, err := s.measureSpread(ctx, o, selected)
	if err != nil {
		return nil, err
	}
	surviving := map[string]bool{}
	for _, c := range survivingHead.Candidates {
		surviving[c.ID] = true
	}
	corpus := map[int]issues.Text{}
	for i, duplicate := range duplicates {
		corpus[i+1] = issues.Text{Title: duplicate.Title, Body: duplicate.Body}
	}
	var drafts []draft
	for i, a := range o.ledger.Attempts {
		if a.PR != o.pr.Number || !a.archJudgment() {
			continue
		}
		for _, answer := range a.SpreadAnswers {
			if answer.Decision != "issue" {
				continue
			}
			key := spreadKey(answer, o.pr.Number)
			answer.Candidates = slices.Clone(answer.Candidates)
			answer.Candidates = slices.DeleteFunc(answer.Candidates, func(c roles.SpreadCitation) bool { return !surviving[byAttempt[i].ids[c.Candidate]] })
			if len(answer.Candidates) == 0 {
				continue
			}
			var paths []string
			var cohort []spread.HeadIdentity
			for _, c := range answer.Candidates {
				identity := identities[byAttempt[i].ids[c.Candidate]]
				cohort = append(cohort, identity)
				for _, name := range identity.Key.Names(head.Revision) {
					paths = append(paths, name.Path)
				}
			}
			slices.Sort(paths)
			paths = slices.Compact(paths)
			if answer.CoveredBy != nil {
				// Recheck coverage at merge. Closed coverage awaits fresh evidence.
				issue, problem, err := s.openIssueByNumber(ctx, *answer.CoveredBy)
				if err != nil {
					return nil, err
				}
				if problem == "" && s.trusts(issue.User.Login) && !isEpic(issue) {
					o.spreadBindings = append(o.spreadBindings, spreadBinding{Key: key, Issue: *answer.CoveredBy, Paths: paths, Cohort: cohort})
				} else if o.pr.Merged {
					o.spreadUnfiled = append(o.spreadUnfiled, fmt.Sprintf("%s: coverage #%d is no longer admitted open work", key, *answer.CoveredBy))
				}
				continue
			}
			candidates := translatedSpreadEvidence(a, byAttempt[i], identities, survivingHead)
			d, err := spreadDraft(answer, candidates, o.pr.Number)
			if err != nil {
				// A later rename may lengthen the rendered evidence. A
				// correction that no longer fits is unfiled, not a merge hold.
				if o.pr.Merged {
					o.spreadUnfiled = append(o.spreadUnfiled, key+": "+err.Error())
				}
				continue
			}
			// Keep the duplicate finding when its draft covers the same correction.
			d.Key = key
			if match, matched := issues.Duplicate(issues.Text{Title: d.Title, Body: d.Body}, corpus, func(int) bool { return true }); matched {
				o.spreadBindings = append(o.spreadBindings, spreadBinding{Key: key, DuplicateKey: duplicates[match.Number-1].Key, Paths: paths, Cohort: cohort})
				continue
			}
			drafts = append(drafts, d)
			o.spreadBindings = append(o.spreadBindings, spreadBinding{Key: key, Paths: paths, Cohort: cohort})
		}
	}
	return drafts, nil
}

// Preserve the review's citation indices while expressing both kinds of
// evidence at the surviving paths and coordinates.
func translatedSpreadEvidence(a Attempt, match spreadMatch, current map[string]spread.HeadIdentity, measured spread.Head) []spread.Candidate {
	candidates := slices.Clone(a.SpreadCandidates)
	for i := range candidates {
		c := &candidates[i]
		next, ok := current[match.ids[c.ID]]
		if !ok {
			continue
		}
		oldIndex := slices.IndexFunc(a.SpreadIdentities, func(id spread.HeadIdentity) bool { return id.ID == c.ID })
		pathLimit := len(c.Paths)
		c.Paths = nil
		for _, name := range next.Key.Names(match.translation.End) {
			c.Paths = append(c.Paths, name.Path)
		}
		if c.Kind != spread.AuthorDecision {
			// Keep the previous path excerpt limit while the complete cohort
			// remains in the binding. Every cited site is refreshed below.
			c.Paths = c.Paths[:min(pathLimit, len(c.Paths))]
		}
		c.Sites = slices.Clone(c.Sites)
		for j := range c.Sites {
			site := &c.Sites[j]
			path := site.Path
			if oldIndex >= 0 {
				name := match.translation.Follow(spread.Name{Path: site.Path, Revision: a.Head}).Name
				path = name.Path
			}
			if c.Kind != spread.AuthorDecision {
				if surviving, ok := measured.SiteAtPath(next.ID, path); ok {
					*site = surviving
				}
				continue
			}
			if oldIndex < 0 {
				continue
			}
			prior := a.SpreadIdentities[oldIndex]
			index := slices.IndexFunc(prior.CheckedSites, func(checked spread.CheckedSite) bool {
				return checked.Path == site.Path && checked.Line == site.NewLine
			})
			if index < 0 {
				continue
			}
			checked := prior.CheckedSites[index]
			nextIndex := slices.IndexFunc(next.CheckedSites, func(s spread.CheckedSite) bool {
				return s.Path == path && s.Digest == checked.Digest
			})
			if nextIndex >= 0 {
				site.Path, site.NewLine = next.CheckedSites[nextIndex].Path, next.CheckedSites[nextIndex].Line
			}
		}
	}
	return candidates
}
