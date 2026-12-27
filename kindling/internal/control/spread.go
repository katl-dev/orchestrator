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

func (s *Kindling) spreadBase(o observed) string {
	if o.pr.Base.Ref != "" {
		return "origin/" + o.pr.Base.Ref
	}
	return s.defaultRef()
}

func (s *Kindling) measureSpread(ctx context.Context, o observed, selected map[string]bool) (spread.Head, error) {
	cfg := s.config()
	if len(cfg.Architecture.Code) == 0 && len(cfg.Architecture.Tests) == 0 {
		return spread.Head{}, nil
	}
	base, head := s.spreadBase(o), o.pr.Head.SHA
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
	git := s.ws.literalMirrorGit(ctx)
	if selected != nil {
		return spread.SurvivingHead(git, base, head, cfg.Architecture.Classify, cfg.Spread, selected)
	}
	return spread.MeasureHead(git, base, head, cfg.Architecture.Classify, cfg.Spread)
}

func (s *Kindling) spreadBrief(ctx context.Context, o observed) (string, []spread.Evidence, error) {
	var b strings.Builder
	if len(o.spreadHead.Candidates) == 0 {
		writeDiscardedSites(&b, o.spreadHead.Discarded)
		return b.String(), nil, nil
	}
	all, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		return "", nil, err
	}
	corpus := s.spreadCorpus(all, o.issue.Number)
	scorer := issues.NewScorer(corpus)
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
		e := writeSpreadCandidate(&b, c)
		query := issues.Text{Title: "Repeated edit " + c.Edit.Before + " " + c.Edit.After, Body: strings.Join(c.Paths, " ")}
		if c.Kind == spread.AuthorDecision {
			query.Title = c.Decision
		}
		writeSpreadMatches(&b, scorer, corpus, query, &e)
		evidence = append(evidence, e)
	}
	return b.String(), evidence, nil
}

func quoteSpread(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

func spreadDescription(c spread.Candidate, limit int) string {
	if c.Kind == spread.AuthorDecision {
		return "Author decision " + quoteSpread(c.Decision)
	}
	return fmt.Sprintf("Edit %s -> %s", quoteSpread(truncateBytes(c.Edit.Before, limit)), quoteSpread(truncateBytes(c.Edit.After, limit)))
}

func writeSpreadCandidate(b *strings.Builder, c spread.Candidate) spread.Evidence {
	fmt.Fprintf(b, "\nSpread candidate %d, identifier %s, %d paths (%d sites omitted). %s",
		c.Number, c.ID, c.FileCount, c.OmittedSites, spreadDescription(c, max(len(c.Edit.Before), len(c.Edit.After))))
	writeOmittedBytes(b, c.OmittedBeforeBytes, c.OmittedAfterBytes)
	b.WriteByte('\n')
	e := spread.Evidence{ID: c.ID, Sites: map[string]string{}, Matches: map[int]bool{}}
	for i, site := range c.Sites {
		id := strconv.Itoa(i + 1)
		e.Sites[id] = site.Path
		fmt.Fprintf(b, "Evidence %s at %s (old line %d, new line %d): %s -> %s",
			id, quoteSpread(site.Path), site.OldLine, site.NewLine, quoteSpread(site.Before), quoteSpread(site.After))
		writeOmittedBytes(b, site.OmittedBeforeBytes, site.OmittedAfterBytes)
		b.WriteByte('\n')
	}
	return e
}

func writeOmittedBytes(b *strings.Builder, before, after int) {
	if before+after > 0 {
		fmt.Fprintf(b, " (%d before bytes, %d after bytes omitted)", before, after)
	}
}

func writeDiscardedSites(b *strings.Builder, sites []roles.DecisionSite) {
	for _, site := range sites {
		fmt.Fprintf(b, "\nDiscarded author site %s:%d (no verified remaining addition).\n", quoteSpread(truncateBytes(site.Path, 128)), site.Line)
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

func spreadDraft(a roles.SpreadAnswer, candidates []spread.Candidate, pr int) (draft, error) {
	var evidence strings.Builder
	heading := "Repeated-edit evidence"
	for _, citation := range a.Candidates {
		for _, c := range candidates {
			if c.ID != citation.Candidate {
				continue
			}
			if c.Kind == spread.AuthorDecision {
				heading = "Spread evidence"
			}
			fmt.Fprintf(&evidence, "\n- %s across %d files\n", spreadDescription(c, 256), c.FileCount)
			for _, id := range citation.Evidence {
				index, err := strconv.Atoi(id)
				if err == nil && index >= 1 && index <= len(c.Sites) {
					site := c.Sites[index-1]
					fmt.Fprintf(&evidence, "  - %s:%d: %s to %s\n", quoteSpread(site.Path), site.NewLine,
						quoteSpread(truncateBytes(site.Before, 256)), quoteSpread(truncateBytes(site.After, 256)))
				}
			}
		}
	}
	paths := spreadPaths(a, candidates)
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
	fmt.Fprintf(b, "\nRepeated-edit answers on %s:\n", shortSHA(a.Head))
	if slices.ContainsFunc(a.SpreadCandidates, func(c spread.Candidate) bool { return c.Kind == spread.AuthorDecision }) {
		b.WriteString("Includes checked author decisions.\n")
	}
	for _, c := range a.SpreadCandidates {
		fmt.Fprintf(b, "\n- %s, %d paths, %s\n", c.ID, c.FileCount, spreadDescription(c, 256))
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
	cfg := s.config().Architecture
	if len(cfg.Code)+len(cfg.Tests) == 0 {
		return nil, nil
	}
	byHead := map[string][]spreadJudgment{}
	var first string
	for i, a := range o.ledger.Attempts {
		if a.PR != o.pr.Number || !a.archJudgment() {
			continue
		}
		// Author decisions are published with the judgment. Filing them
		// requires a checked account on the squash (#1402).
		repeated := map[string]bool{}
		for _, c := range a.SpreadCandidates {
			repeated[c.ID] = c.Kind != spread.AuthorDecision
		}
		for _, answer := range a.SpreadAnswers {
			if answer.Decision == "issue" {
				for _, c := range answer.Candidates {
					if repeated[c.Candidate] {
						byHead[a.Head] = append(byHead[a.Head], spreadJudgment{i, c.Candidate})
						if first == "" {
							first = a.Head
						}
					}
				}
			}
		}
	}
	if first == "" {
		return nil, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	measurement := spreadMeasurement{s: s, o: *o, heads: map[string]spread.Head{}}
	carried, err := measurement.carry(readCtx, byHead, first)
	if err != nil {
		return nil, err
	}
	selected := map[string]bool{}
	for _, id := range carried {
		selected[id] = true
	}
	if len(selected) == 0 {
		return nil, nil
	}
	head, err := s.measureSpread(readCtx, *o, selected)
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
			answer.Candidates = slices.DeleteFunc(answer.Candidates, func(c roles.SpreadCitation) bool {
				return !surviving[carried[spreadJudgment{i, c.Candidate}]]
			})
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

// spreadMeasurement keeps one measurement per revision during a judgment
// walk. The account is needed for observation and omitted during filing.
type spreadMeasurement struct {
	s        *Kindling
	o        observed
	accounts bool
	synced   bool
	heads    map[string]spread.Head
}

func (m *spreadMeasurement) measure(ctx context.Context, revision string) (spread.Head, error) {
	if h, seen := m.heads[revision]; seen {
		return h, nil
	}
	found, err := m.s.architectureRevision(ctx, m.o, revision, &m.synced)
	if err != nil {
		return spread.Head{}, err
	}
	if !found {
		m.heads[revision] = spread.Head{}
		return spread.Head{}, nil
	}

	var account spread.DecisionAccount
	var revisions []string
	if m.accounts {
		author, rewrites := m.o.ledger.authorship(revision, config.RoleImplementer, false)
		if author != nil {
			if author.DecisionAccount != nil {
				account = *author.DecisionAccount
			} else {
				// Legacy coordinates cannot authenticate the cited text.
				for _, group := range author.Decisions {
					account.Discarded = append(account.Discarded, group.Sites...)
				}
			}
			account.Revision = author.Head
			if len(account.Groups) > 0 {
				for _, rewrite := range rewrites {
					revisions = append(revisions, rewrite.From)
				}
			}
		}
	}

	cfg := m.s.config()
	git, base := m.s.ws.literalMirrorGit(ctx), m.s.spreadBase(m.o)
	var h spread.Head
	for _, rev := range append(revisions, revision) {
		if cached, seen := m.heads[rev]; seen {
			h = cached
		} else {
			if rev == revision || m.s.ws.hasCommit(ctx, rev) {
				h, err = spread.MeasureHead(git, base, rev, cfg.Architecture.Classify, cfg.Spread, account)
				if err != nil {
					return spread.Head{}, err
				}
			} else {
				h = spread.Head{}
			}
			m.heads[rev] = h
		}
		if h.Revision == "" {
			// Missing text breaks continuity just like a discarded site.
			for _, group := range account.Groups {
				for _, site := range group.Sites {
					account.Discarded = append(account.Discarded, site.DecisionSite)
				}
			}
			account.Groups = nil
		} else {
			account = spread.DecisionAccount{Revision: rev, Groups: h.Decisions, Discarded: h.Discarded}
		}
	}
	return h, nil
}

// spreadRevisions walks the deliveries back in ledger order. A rewrite
// names its source head. An unrecorded head or a delivery without From
// follows the previous delivery.
func spreadRevisions(attempts []Attempt, from, head string) []string {
	revisions := []string{head}
	deliveries := map[string]int{}
	for _, a := range attempts {
		if spreadDelivery(a) {
			deliveries[a.Head]++
		}
	}
	seekDelivery := deliveries[head] == 0
	for _, a := range slices.Backward(attempts) {
		if head == from {
			break
		}
		if !spreadDelivery(a) {
			continue
		}
		deliveries[a.Head]--
		if seekDelivery && a.Head != head {
			head = a.Head
			revisions = append(revisions, head)
		}
		if a.Head != head || head == from {
			continue
		}
		seekDelivery = !a.rewrote() || a.From == a.Head
		if !seekDelivery {
			head = a.From
			revisions = append(revisions, head)
			seekDelivery = deliveries[head] == 0
		}
	}
	slices.Reverse(revisions)
	return revisions
}

func spreadDelivery(a Attempt) bool {
	return a.Head != "" && !a.Unchanged &&
		(a.rewrote() && a.From != a.Head || a.Outcome == outcomeDone && writes(a.Role))
}

type spreadJudgment struct {
	attempt int
	id      string
}

// carry maps immutable judgment identifiers to identities on the last head.
// A measured absence retires an identifier, even if the same edit returns.
func (m *spreadMeasurement) carry(ctx context.Context, byHead map[string][]spreadJudgment, first string) (map[spreadJudgment]string, error) {
	carried := map[spreadJudgment]string{}
	current := m.o.pr.Head.SHA
	if first == current {
		// These judgments already use the PR head's identifiers. Filing can
		// check them against the squash without recovering its source branch.
		for _, judgment := range byHead[current] {
			carried[judgment] = judgment.id
		}
		return carried, nil
	}
	var previous spread.Head
	for step, revision := range spreadRevisions(m.o.ledger.Attempts, first, current) {
		head, err := m.measure(ctx, revision)
		if err != nil {
			return nil, err
		}
		if head.Revision != "" && len(carried) > 0 {
			var matches map[string]string
			known, present := spreadIDs(previous), spreadIDs(head)
			if len(known) > 0 && len(present) > 0 {
				translation, err := spread.ReadTreeTranslation(m.s.ws.literalMirrorGit(ctx), previous.Revision, revision, m.s.config().Architecture.Classify)
				if err != nil {
					return nil, err
				}
				matches = spread.MatchHead(previous, head, translation)
			}
			for judgment, id := range carried {
				switch {
				case matches[id] != "":
					carried[judgment] = matches[id]
				case !known[id] && present[id]:
					// A missing tree or a legacy measurement can only
					// support equality at the next available head.
				default:
					delete(carried, judgment)
				}
			}
		}
		for _, judgment := range byHead[revision] {
			carried[judgment] = judgment.id
		}
		for _, id := range m.nitSettled(head) {
			// Negative indexes distinguish implicit nit exclusions from
			// recorded judgments, whose keys can select a filing.
			carried[spreadJudgment{-1 - step, id}] = id
		}
		previous = head
	}
	return carried, nil
}

func spreadIDs(head spread.Head) map[string]bool {
	ids := make(map[string]bool, len(head.Identities))
	for _, identity := range head.Identities {
		ids[identity.ID] = true
	}
	return ids
}

// A nit delivery settles the author identities it leaves on its head
// without creating a judgment or a filing.
func (m *spreadMeasurement) nitSettled(head spread.Head) []string {
	if !m.accounts || m.o.ledger.nitDelivery(head.Revision) == nil {
		return nil
	}
	var ids []string
	for _, identity := range head.Identities {
		if identity.Kind == spread.AuthorDecision {
			ids = append(ids, identity.ID)
		}
	}
	return ids
}

func (m *spreadMeasurement) pending(ctx context.Context, head spread.Head) (spread.Head, error) {
	byHead := map[string][]spreadJudgment{}
	var first string
	settled := map[string]bool{}
	for i, a := range m.o.ledger.Attempts {
		if a.PR != m.o.pr.Number || a.Outcome == outcomeMore || len(a.SpreadCandidates) == 0 {
			continue
		}
		for _, c := range a.SpreadCandidates {
			if a.Head == head.Revision {
				settled[c.ID] = true
			} else {
				byHead[a.Head] = append(byHead[a.Head], spreadJudgment{i, c.ID})
				if first == "" {
					first = a.Head
				}
			}
		}
	}
	for _, id := range m.nitSettled(head) {
		settled[id] = true
	}
	head.Candidates = slices.DeleteFunc(slices.Clone(head.Candidates), func(c spread.Candidate) bool { return settled[c.ID] })
	if len(head.Candidates) == 0 || first == "" {
		return head, nil
	}
	carried, err := m.carry(ctx, byHead, first)
	if err != nil {
		return spread.Head{}, err
	}
	for _, id := range carried {
		settled[id] = true
	}
	head.Candidates = slices.DeleteFunc(head.Candidates, func(c spread.Candidate) bool { return settled[c.ID] })
	return head, nil
}
