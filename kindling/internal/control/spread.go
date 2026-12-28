package control

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func (s *Kindling) spreadBase(o observed) string {
	if o.pr.Merged {
		return o.pr.MergeCommitSHA + "^"
	}
	if o.pr.Base.Ref != "" {
		return "origin/" + o.pr.Base.Ref
	}
	return s.defaultRef()
}

func (s *Kindling) measureSpread(ctx context.Context, o observed, selected map[string]bool, accounts ...spread.DecisionAccount) (spread.Head, error) {
	head := o.pr.Head.SHA
	if o.pr.Merged {
		head = o.pr.MergeCommitSHA
		if head == "" {
			return spread.Head{}, fmt.Errorf("merged PR #%d has no merge commit SHA", o.pr.Number)
		}
	}
	cfg := s.config()
	if len(cfg.Architecture.Code) == 0 && len(cfg.Architecture.Tests) == 0 {
		return spread.Head{}, nil
	}
	base := s.spreadBase(o)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	git := s.ws.literalMirrorGit(ctx)
	if selected != nil {
		return spread.SurvivingHead(git, base, head, cfg.Architecture.Classify, cfg.Spread, selected, accounts...)
	}
	return spread.MeasureHead(git, base, head, cfg.Architecture.Classify, cfg.Spread, accounts...)
}

func (s *Kindling) spreadBrief(ctx context.Context, o observed) (string, []spread.Evidence, error) {
	var b strings.Builder
	if len(o.spreadHead.Candidates) == 0 {
		writeDiscardedSites(&b, o.spreadHead.Discarded)
		return clipSpreadContext(b.String()), nil, nil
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
	preamble := clipSpreadContext(b.String())
	b.Reset()
	b.WriteString(preamble)
	candidates := o.spreadHead.Candidates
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
		query := issues.Text{Title: "Repeated edit " + c.Edit.Before + " " + c.Edit.After, Body: strings.Join(c.Paths, " ")}
		if c.Kind == spread.AuthorDecision {
			query.Title = c.Decision
		}
		numbers := spreadMatches(scorer, corpus, query, nil)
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
		writeSpreadMatches(&b, corpus, space.numbers, &e, allowance-(b.Len()-start))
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

func writeSpreadCandidate(b *strings.Builder, c spread.Candidate, allowance int) spread.Evidence {
	e := spread.Evidence{ID: c.ID, Sites: map[string]string{}, Matches: map[int]bool{}}
	for i, site := range c.Sites {
		e.Sites[strconv.Itoa(i+1)] = site.Path
	}
	// Re-render long excerpts as needed. Keep the identifiers and line
	// locations even when the surrounding text needs clipping.
	var block strings.Builder
	render := func(width int) {
		block.Reset()
		clip := func(text string, omitted int) (string, int) {
			if len(text) <= width {
				return text, omitted
			}
			prefix := strings.TrimSuffix(truncateBytes(text, width), "…")
			return prefix, omitted + len(text) - len(prefix)
		}
		display := c
		display.Decision, display.OmittedAfterBytes = clip(c.Decision, c.OmittedAfterBytes)
		display.Edit.Before, display.OmittedBeforeBytes = clip(c.Edit.Before, c.OmittedBeforeBytes)
		display.Edit.After, display.OmittedAfterBytes = clip(c.Edit.After, display.OmittedAfterBytes)
		fmt.Fprintf(&block, "\nSpread candidate %d, identifier %s, %d paths (%d sites omitted). %s",
			c.Number, c.ID, c.FileCount, c.OmittedSites, spreadDescription(display, width))
		writeOmittedBytes(&block, display.OmittedBeforeBytes, display.OmittedAfterBytes)
		block.WriteByte('\n')
		for i, site := range c.Sites {
			before, omittedBefore := clip(site.Before, site.OmittedBeforeBytes)
			after, omittedAfter := clip(site.After, site.OmittedAfterBytes)
			fmt.Fprintf(&block, "Evidence %d at %s (old line %d, new line %d): %s -> %s",
				i+1, quoteSpread(truncateBytes(site.Path, max(256, width))), site.OldLine, site.NewLine, quoteSpread(before), quoteSpread(after))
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

func writeDiscardedSites(b *strings.Builder, sites []roles.DecisionSite) {
	for _, site := range sites {
		fmt.Fprintf(b, "\nDiscarded author site %s:%d (no verified remaining addition).\n", quoteSpread(truncateBytes(site.Path, 128)), site.Line)
	}
}

func clipSpreadContext(context string) string {
	const limit = spread.MaxEvidenceBytes / 8
	if len(context) <= limit {
		return context
	}
	const notice = "\nAdditional spread context omitted.\n"
	return truncateBytes(context, limit-len(notice)-len("…")) + notice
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

// spreadMatches offers the related issues that are admitted open work,
// then the best text matches.
func spreadMatches(scorer *issues.Scorer, corpus map[int]issues.Text, query issues.Text, related []int) []int {
	const limit = 5
	var numbers []int
	offer := func(number int) {
		if _, admitted := corpus[number]; admitted && !slices.Contains(numbers, number) && len(numbers) < limit {
			numbers = append(numbers, number)
		}
	}
	for _, number := range related {
		offer(number)
	}
	for _, match := range scorer.Rank(query, -1) {
		if match.Score < issues.MatchFloor || len(numbers) >= limit {
			break
		}
		offer(match.Number)
	}
	return numbers
}

// A negative allowance leaves the existing excerpt limit in force.
func writeSpreadMatches(b *strings.Builder, corpus map[int]issues.Text, numbers []int, e *spread.Evidence, allowance int) {
	for i, number := range numbers {
		t := corpus[number]
		label := fmt.Sprintf("Possible coverage #%d: ", number)
		excerpt := t.Title + "\n" + truncateBytes(t.Body, 2000)
		if allowance >= 0 {
			room := allowance/(len(numbers)-i) - len(label) - 1
			if len(excerpt) > room {
				excerpt = truncateBytes(excerpt, room-len("…"))
			}
			allowance -= len(label) + len(excerpt) + 1
		}
		e.Matches[number] = true
		fmt.Fprintf(b, "%s%s\n", label, excerpt)
	}
}

const unitContextText = "\n## Units gaining code files\n\nThis change adds code files to units that already qualified in the latest default-branch window. Consider whether each new file extends the same obligation. The rows are context for the candidates above. They are not candidates, need no answer and cannot be cited. An issue number is the one recorded for the row at that window.\n"

// unitContext annotates a review that is already due. Whatever makes the
// window's rows unavailable only omits the note.
func (s *Kindling) unitContext(o observed, rendered int) string {
	if len(o.spreadHead.Structure.Creations) == 0 {
		return ""
	}
	doc, err := s.store.loadSpread()
	if err != nil {
		s.log.Warn("read unit context", "pr", o.pr.Number, "err", err)
		return ""
	}
	summary, found := doc.Summaries[doc.Cursor]
	if !found || !samePathClasses(summary.Paths, windowPaths(s.config().Architecture)) {
		return ""
	}
	note, ok := spread.NewUnitNote(doc.Cursor, summary.Units, o.spreadHead, func(key spread.Key) int {
		return doc.Dispositions[windowKey(key)].Issue
	}, rendered, len(unitContextText)+1)
	if !ok {
		return ""
	}
	data, _ := json.Marshal(note)
	return unitContextText + string(data) + "\n"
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
	return renderSpreadDraft(a, spreadKey(a, pr), heading+":"+evidence.String(), spreadPaths(a, candidates)...)
}

func renderSpreadDraft(a roles.SpreadAnswer, key, evidence string, paths ...string) (draft, error) {
	c := a.Correction
	details := fmt.Sprintf("\n\nObligation: %s\n\nNext edit: %s\n\nCost: %s\n\nReason: %s\n\n%s",
		a.Obligation, a.NextEdit, a.Cost, a.Reason, c.Change)
	if c.PlanningReason != "" {
		details += "\n\nPlanning: " + c.PlanningReason
	}
	evidence = field.Neutralise(evidence)
	details = field.Neutralise(details) + "\n\n"
	acceptance := doneWhenHeading + " " + field.Neutralise(c.Acceptance)
	room := field.ProseCap - utf8.RuneCountInString(evidence+details+acceptance)
	prefix := evidence + spreadDraftPathLine(paths, room) + details
	body := prefix + acceptance
	sectionPrefix, _, ok := issues.SectionWithPrefix(body, doneWhenName)
	title := field.Neutralise(c.Title)
	_, titleErr := field.NewLine(title, field.LineCap)
	_, bodyErr := field.NewProse(body, field.ProseCap)
	if len(body) > maxDraftBody || titleErr != nil || bodyErr != nil || !ok || sectionPrefix != prefix {
		return draft{}, fmt.Errorf("rendered correction exceeds the draft bounds or lacks the acceptance section")
	}
	kindlingChange := mentionsKindling(title, body) || slices.ContainsFunc(paths, func(path string) bool {
		return mentionsKindling("", path)
	})
	return draft{
		Key: key, Title: title, Body: body, Kind: c.Kind,
		KindlingChange: kindlingChange, NoPlan: c.Planning == "direct",
	}, nil
}

// The path list is supplemental to the cited sites and uses only the space
// left after the evidence and correction. Keep whole paths and mark omissions.
func spreadDraftPathLine(paths []string, room int) string {
	const label, separator = "\nAffected paths: ", ", "
	if len(paths) == 0 || room <= len(label) {
		return ""
	}
	line := label + field.Neutralise(strings.Join(paths, separator))
	if utf8.RuneCountInString(line) <= room {
		return line
	}
	remaining := room - len(label) - len(fmt.Sprintf(" (%d more paths omitted)", len(paths)))
	var kept []string
	for _, path := range paths {
		path = field.Neutralise(path)
		cost := utf8.RuneCountInString(path)
		if len(kept) > 0 {
			cost += len(separator)
		}
		if cost > remaining {
			break
		}
		kept = append(kept, path)
		remaining -= cost
	}
	if len(kept) > 0 {
		return fmt.Sprintf("%s%s (%d more paths omitted)", label, strings.Join(kept, separator), len(paths)-len(kept))
	}
	line = fmt.Sprintf("%s%d paths omitted", label, len(paths))
	if len(line) <= room {
		return line
	}
	return ""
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
	Cohort       []spread.HeadIdentity
}

func (s *Kindling) spreadDraftsForHead(ctx context.Context, o *observed, duplicates []draft) ([]draft, error) {
	cfg := s.config().Architecture
	if len(cfg.Code)+len(cfg.Tests) == 0 {
		return nil, nil
	}
	byHead := map[string][]spreadJudgment{}
	var first string
	author, _ := o.ledger.authorship(o.pr.Head.SHA, config.RoleImplementer, false)
	recordAccount := o.pr.Merged && author != nil && author.DecisionAccount != nil && len(author.DecisionAccount.Groups) > 0
	accounts := recordAccount
	for i, a := range o.ledger.Attempts {
		if a.PR != o.pr.Number || !a.archJudgment() {
			continue
		}
		kinds := map[string]spread.CandidateKind{}
		for _, c := range a.SpreadCandidates {
			kinds[c.ID] = c.Kind
		}
		for _, answer := range a.SpreadAnswers {
			if answer.Decision == "issue" {
				for _, c := range answer.Candidates {
					if kind, known := kinds[c.Candidate]; known {
						accounts = accounts || kind == spread.AuthorDecision
						byHead[a.Head] = append(byHead[a.Head], spreadJudgment{i, c.Candidate})
						if first == "" {
							first = a.Head
						}
					}
				}
			}
		}
	}
	if first == "" && !recordAccount {
		return nil, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if o.pr.Merged {
		if o.pr.MergeCommitSHA == "" {
			detail, err := s.gh.PR(readCtx, o.pr.Number)
			if err != nil {
				return nil, err
			}
			if !detail.Merged || detail.MergeCommitSHA == "" {
				return nil, fmt.Errorf("merged PR #%d has no merge commit SHA", o.pr.Number)
			}
			pr := *o.pr
			pr.MergeCommitSHA = detail.MergeCommitSHA
			o.pr = &pr
		}
		// Fetch the squash before measuring source heads against its parent.
		if !s.ws.hasCommit(readCtx, o.pr.MergeCommitSHA) {
			if err := s.ws.sync(readCtx); err != nil {
				return nil, err
			}
			if !s.ws.hasCommit(readCtx, o.pr.MergeCommitSHA) {
				return nil, fmt.Errorf("merge commit %s for PR #%d is missing after fetch", o.pr.MergeCommitSHA, o.pr.Number)
			}
		}
	}
	measurement := spreadMeasurement{s: s, o: *o, accounts: accounts, heads: map[string]spread.Head{}}
	if accounts && first != "" {
		measurement.translations = map[string]spread.Translation{}
	}
	var carried map[spreadJudgment]string
	if first != "" {
		var err error
		carried, err = measurement.carry(readCtx, byHead, first)
		if err != nil {
			return nil, err
		}
	}
	selected := map[string]bool{}
	for judgment, id := range carried {
		if judgment.attempt >= 0 {
			selected[id] = true
		}
	}
	var prHead spread.Head
	var account []spread.DecisionAccount
	if accounts {
		var err error
		prHead, err = measurement.measure(readCtx, o.pr.Head.SHA)
		if err != nil {
			return nil, err
		}
		account = append(account, spread.DecisionAccount{Revision: prHead.Revision, Groups: prHead.Decisions})
	}
	head, err := s.measureSpread(readCtx, *o, selected, account...)
	if err != nil {
		return nil, err
	}
	if o.pr.Merged {
		o.spreadMerged = &spreadMerge{Revision: head.Revision}
		for _, group := range head.Decisions {
			if len(group.Sites) > 0 {
				o.spreadMerged.Decisions = append(o.spreadMerged.Decisions, group)
			}
		}
		if len(head.Discarded) > 0 {
			s.log.Info("discarded author decision sites at merge", "pr", o.pr.Number, "sites", head.Discarded)
		}
	}
	evidence := spreadFilingEvidence{
		atHead: spreadIdentitiesByID(prHead), surviving: spreadIdentitiesByID(head), sites: map[string][]spread.Site{},
		decisions: spread.MatchDecisions(prHead, head), rewrites: measurement.translations,
		carried: carried, from: prHead.Revision, to: head.Revision,
	}
	for _, c := range head.Candidates {
		if c.Kind == spread.AuthorDecision {
			evidence.sites[c.ID] = c.Sites
		}
	}
	if len(evidence.decisions) > 0 && evidence.from != evidence.to {
		evidence.squash, err = spread.ReadTreeTranslation(s.ws.literalMirrorGit(readCtx), evidence.from, evidence.to, cfg.Classify)
		if err != nil {
			return nil, err
		}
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
			citations, candidates, cohort := evidence.correction(a, i, answer.Candidates)
			if len(citations) == 0 {
				continue
			}
			answer.Candidates = citations
			binding := spreadBinding{Key: key, Paths: spreadPaths(answer, candidates), Cohort: cohort}
			if answer.CoveredBy != nil {
				// Recheck coverage at merge. Closed coverage awaits fresh evidence.
				issue, problem, err := s.openIssueByNumber(ctx, *answer.CoveredBy)
				if err != nil {
					return nil, err
				}
				if problem == "" && s.trusts(issue.User.Login) && !isEpic(issue) {
					binding.Issue = *answer.CoveredBy
					o.spreadBindings = append(o.spreadBindings, binding)
				} else if o.pr.Merged {
					o.spreadUnfiled = append(o.spreadUnfiled, fmt.Sprintf("%s: coverage #%d is no longer admitted open work", key, *answer.CoveredBy))
				}
				continue
			}
			d, err := spreadDraft(answer, candidates, o.pr.Number)
			if err != nil {
				if o.pr.Merged {
					o.spreadUnfiled = append(o.spreadUnfiled, key+": "+err.Error())
				}
				continue
			}
			// Keep the duplicate finding when its draft covers the same correction.
			d.Key = key
			if match, matched := issues.Duplicate(issues.Text{Title: d.Title, Body: d.Body}, corpus, func(int) bool { return true }); matched {
				binding.DuplicateKey = duplicates[match.Number-1].Key
			} else {
				drafts = append(drafts, d)
			}
			o.spreadBindings = append(o.spreadBindings, binding)
		}
	}
	return drafts, nil
}

type spreadFilingEvidence struct {
	atHead, surviving map[string]spread.HeadIdentity
	sites             map[string][]spread.Site
	decisions         map[string]string
	rewrites          map[string]spread.Translation
	carried           map[spreadJudgment]string
	squash            spread.Translation
	from, to          string
}

func spreadIdentitiesByID(head spread.Head) map[string]spread.HeadIdentity {
	identities := make(map[string]spread.HeadIdentity, len(head.Identities))
	for _, identity := range head.Identities {
		identities[identity.ID] = identity
	}
	return identities
}

func (e spreadFilingEvidence) correction(a Attempt, attempt int, cited []roles.SpreadCitation) ([]roles.SpreadCitation, []spread.Candidate, []spread.HeadIdentity) {
	var citations []roles.SpreadCitation
	var candidates []spread.Candidate
	var cohort []spread.HeadIdentity
	for _, citation := range cited {
		id := e.carried[spreadJudgment{attempt, citation.Candidate}]
		index := slices.IndexFunc(a.SpreadCandidates, func(c spread.Candidate) bool { return c.ID == citation.Candidate })
		if id == "" || index < 0 {
			continue
		}
		candidate := a.SpreadCandidates[index]
		survivingID := id
		if candidate.Kind == spread.AuthorDecision {
			survivingID = e.decisions[id]
		}
		identity, ok := e.surviving[survivingID]
		if !ok {
			continue
		}
		if candidate.Kind == spread.AuthorDecision {
			// Membership describes the complete judged cohort, including names
			// retired at the squash. CheckedSites describes only surviving additions.
			identity.ID, identity.Decision = candidate.ID, candidate.Decision
			identity.Key = e.atHead[id].Key
			if e.from != e.to {
				identity.Key, _ = e.squash.TranslateKey(identity.Key, e.from)
			}
			candidate.Paths = nil
			for _, name := range identity.Key.Names(e.to) {
				candidate.Paths = append(candidate.Paths, name.Path)
			}
			candidate.Sites = e.decisionSites(a.Head, candidate.Sites, citation.Evidence, e.sites[survivingID])
			citation.Evidence = nil
			for i := range candidate.Sites {
				citation.Evidence = append(citation.Evidence, strconv.Itoa(i+1))
			}
		}
		citations = append(citations, citation)
		candidates = append(candidates, candidate)
		cohort = append(cohort, identity)
	}
	return citations, candidates, cohort
}

func (e spreadFilingEvidence) currentPath(revision, path string) string {
	name := spread.Name{Revision: revision, Path: path}
	for range len(e.rewrites) {
		step, ok := e.rewrites[name.Revision]
		if !ok || name.Revision == e.from || name.State != spread.Live {
			break
		}
		name = step.Follow(name).Name
	}
	if e.from != e.to && name.State == spread.Live {
		name.Revision = e.from
		name = e.squash.Follow(name).Name
	}
	if name.State != spread.Live {
		return ""
	}
	return name.Path
}

// Keep the cited paths where they still support the correction, then replace
// lost citations in path order.
func (e spreadFilingEvidence) decisionSites(revision string, judged []spread.Site, cited []string, checked []spread.Site) []spread.Site {
	byPath := map[string]spread.Site{}
	for _, site := range checked {
		byPath[site.Path] = site
	}
	var sites []spread.Site
	add := func(path string) {
		if site, ok := byPath[path]; ok && len(sites) < len(cited) {
			sites = append(sites, site)
			delete(byPath, path)
		}
	}
	for _, id := range cited {
		i, err := strconv.Atoi(id)
		if err == nil && i >= 1 && i <= len(judged) {
			add(e.currentPath(revision, judged[i-1].Path))
		}
	}
	for _, site := range checked {
		add(site.Path)
	}
	return sites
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
// walk. Author accounts are needed for review and when retaining or rechecking
// author decisions at merge.
type spreadMeasurement struct {
	s            *Kindling
	o            observed
	accounts     bool
	synced       bool
	heads        map[string]spread.Head
	translations map[string]spread.Translation // optional path continuity for citations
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
// follows the previous delivery or restore. A restore abandons the nit
// delivery, and its Head is the predecessor of what follows, even when
// no delivery recorded that head.
func spreadRevisions(attempts []Attempt, from, head string) []string {
	var rows []*Attempt
	for i := range attempts {
		a := &attempts[i]
		switch {
		case a.Outcome == outcomeRestored:
			for j, previous := range slices.Backward(rows) {
				if previous.Outcome != outcomeRestored && previous.Head == a.From {
					rows = rows[:j]
					break
				}
			}
			rows = append(rows, a)
		case spreadDelivery(*a):
			rows = append(rows, a)
		}
	}

	deliveries := map[string]int{}
	for _, a := range rows {
		if a.Outcome != outcomeRestored {
			deliveries[a.Head]++
		}
	}
	revisions := []string{head}
	seekDelivery := deliveries[head] == 0
	for _, a := range slices.Backward(rows) {
		if head == from {
			break
		}
		if a.Outcome == outcomeRestored {
			if seekDelivery {
				if a.Head != head {
					head = a.Head
					revisions = append(revisions, head)
				}
				seekDelivery = deliveries[head] == 0
			}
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
				if m.translations != nil && previous.Revision != revision {
					m.translations[previous.Revision] = translation
				}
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
