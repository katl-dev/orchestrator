package workitem

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

func (r reviewController) stepReviewFollowups(ctx context.Context, key controlplane.Key, item itemRecord, cfg target.Config, f Facts) (time.Duration, error) {
	rounds, err := itemReviews(ctx, r.store, key)
	if err != nil {
		return 0, err
	}
	architecture, err := r.architectureRows(ctx, key)
	if err != nil {
		return 0, err
	}
	for _, stored := range architecture {
		rounds = append(rounds, Review{PR: stored.record.PR})
	}
	// Review rows still identify reviewed PRs after closure. WorkItem also
	// records the merged PR when a head lands without a review.
	var numbers []int
	for _, rv := range rounds {
		numbers = append(numbers, rv.PR)
	}
	if f.PR != nil && f.PR.Merged {
		numbers = append(numbers, f.PR.Number)
	}
	if item.ClosedMergedPR != nil {
		numbers = append(numbers, *item.ClosedMergedPR)
	}
	seen := make(map[int]bool)
	var after time.Duration
	var filingErr error
	for _, number := range numbers {
		if number == 0 || seen[number] {
			continue
		}
		seen[number] = true
		next, err := r.fileReviewFollowups(ctx, key, number, item.Issue, cfg, rounds, f.Attempts)
		after = controlplane.Sooner(after, next)
		if errors.Is(err, controlplane.ErrConflict) {
			// Another pass can advance the same filing or review checkpoint.
			r.store.Requeue(key)
		} else if err != nil {
			filingErr = errors.Join(filingErr, fmt.Errorf("file follow-ups for #%d: %w", number, err))
		}
	}
	return after, filingErr
}

func (r reviewController) fileReviewFollowups(ctx context.Context, key controlplane.Key, number, issue int, cfg target.Config, rounds []Review, attempts []controlplane.AttemptRecord) (time.Duration, error) {
	step := fmt.Sprintf("followups:%d", number)
	done, err := r.store.StepRecorded(ctx, key, step)
	if err != nil || done {
		return 0, err
	}
	pr, err := r.issues.PR(ctx, number)
	if errors.Is(err, github.ErrNotFound) {
		return 0, nil
	}
	if err != nil || !pr.Merged && pr.State != "MERGED" {
		return 0, err
	}
	// A checker can finish after a manual merge and record a newer round.
	if slices.ContainsFunc(attempts, func(a controlplane.AttemptRecord) bool {
		return isReviewRole(a.Role) && busy(a) && a.BriefPR == number && a.BriefPRHead == pr.HeadOID
	}) {
		return 0, nil
	}
	rv, err := mergedReview(pr, rounds)
	if err != nil {
		return 0, err
	}
	author, waiting, err := r.authorFollowUps(ctx, attempts, pr.HeadOID)
	if err != nil || waiting {
		return 0, err
	}
	var drafts []filing.Draft
	for _, draft := range author {
		drafts = append(drafts, filing.Draft{
			Key:      draft.Key,
			Title:    reviewLine(draft.Title),
			Body:     reviewProse(draft.Body),
			Kind:     draft.Kind,
			Areas:    draft.Areas,
			Priority: cfg.Priority.FoundWorkOption(),
		})
	}
	var duplicates []spreadDuplicate
	if rv.Reviewer != "" {
		found, checks, err := recordedReviewResults(rv, attempts)
		if err != nil {
			return 0, err
		}
		if err := r.freezeReviewMatches(ctx, key, &rv, checks); err != nil {
			return 0, err
		}
		drafts, duplicates = reviewDrafts(cfg, rv, found, checks, drafts)
	}
	var filed filing.Result
	cause := fmt.Sprintf("no follow-ups for #%d", number)
	if len(drafts) > 0 {
		if r.filer == nil {
			return 0, errors.New("follow-up filing is unavailable")
		}
		// The stable draft keys and PR origin marker detect repeats before
		// this step is recorded, including a create whose response was lost.
		result, after, err := r.filer.File(ctx, filing.Batch{
			Source:          number,
			Home:            issue,
			AuthorFollowUps: len(author) != 0,
			Drafts:          drafts,
			Found:           true,
		})
		filed = result
		switch {
		case err != nil:
			return after, err
		case result.State == filing.Refused:
			cause = fmt.Sprintf("follow-up filing refused for #%d", number)
		case result.State == filing.Filed && after == 0:
			cause = fmt.Sprintf("follow-ups filed for #%d", number)
			if rv.Reviewer != "" {
				cause = fmt.Sprintf("review follow-ups filed for #%d", number)
			}
			var overLimit int
			for _, skipped := range result.OverLimit {
				if skipped {
					overLimit++
				}
			}
			if overLimit > 0 {
				cause = fmt.Sprintf("review follow-ups settled for #%d (%d over the release filing limit)", number, overLimit)
				if rv.Reviewer == "" {
					cause = fmt.Sprintf("follow-ups settled for #%d (%d over the release filing limit)", number, overLimit)
				}
			}
		default:
			return after, nil
		}
	}
	complete, after, err := r.fileHeadArchitecture(ctx, key, issue, pr, drafts, filed, duplicates)
	if err != nil || !complete {
		return after, err
	}
	_, err = r.store.RecordEventOnce(ctx, key, step, cause)
	return 0, err
}

func mergedReview(pr github.PR, rounds []Review) (Review, error) {
	// The plan and risk class may have changed since the merged head was judged.
	var last Review
	for _, rv := range rounds {
		if rv.PR == pr.Number && rv.Head == pr.HeadOID && rv.Generation > last.Generation {
			last = rv
		}
	}
	source, ok := directReview(rounds, last)
	if !ok {
		return Review{}, fmt.Errorf("review %d is missing source review %d", last.Generation, last.CarriedFrom)
	}
	return source, nil
}

func (r reviewController) freezeReviewMatches(ctx context.Context, key controlplane.Key, rv *Review, checks []checkedFinding) error {
	if rv.OpenIssuesAtFiling != nil {
		return nil
	}
	seen := make(map[int]bool)
	open := []int{}
	for i, check := range checks {
		if !fileableFinding(rv.Dispositions[i], check) {
			continue
		}
		number := roles.ParseDuplicate(check.Duplicate).Issue
		if number == 0 || seen[number] {
			continue
		}
		seen[number] = true
		issue, err := r.issues.RefreshIssue(ctx, number)
		switch {
		case errors.Is(err, github.ErrNotFound):
		case err != nil:
			return fmt.Errorf("refresh cited issue #%d: %w", number, err)
		case issue.State == "OPEN":
			open = append(open, number)
		}
	}
	if len(seen) == 0 {
		return nil
	}

	var record reviewRecord
	var row gateCheckRow
	if err := row.load(ctx, r.store, reviewKey(key, rv.Generation), &record); err != nil {
		return err
	}
	if record.OpenIssuesAtFiling == nil {
		// The source row's revision fences this checkpoint against review
		// publication or another pass freezing the same citations.
		record.OpenIssuesAtFiling = open
		if err := row.write(ctx, r.store, row.phase, &record); err != nil {
			return err
		}
	}
	rv.OpenIssuesAtFiling = record.OpenIssuesAtFiling
	return nil
}

// Deliberate duplication: judgeReview in kindling/internal/control/jobs/review/judge.go
// also suffixes review keys to avoid author keys. Share the allocator if both
// controllers use the same draft and batch validation.
func appendReviewDrafts(author, review []filing.Draft) []filing.Draft {
	if len(author) == 0 {
		return review
	}
	used := make(map[string]bool, len(author)+len(review))
	for _, draft := range author {
		used[draft.Key] = true
	}
	for _, draft := range review {
		key := draft.Key
		for suffix := 2; used[draft.Key]; suffix++ {
			draft.Key = key + "-" + strconv.Itoa(suffix)
		}
		used[draft.Key] = true
		author = append(author, draft)
	}
	return author
}

// reviewDrafts combines the filing batch and identifies potential coverage
// for spread corrections, including findings that need no draft of their own.
func reviewDrafts(cfg target.Config, rv Review, found reviewerResult, checks []checkedFinding, author []filing.Draft) ([]filing.Draft, []spreadDuplicate) {
	authorKeys := make([]string, len(author))
	for i, draft := range author {
		authorKeys[i] = draft.Key
	}
	planned, duplicateOf := planReviewFollowups(cfg, rv, found, checks, authorKeys)
	architecture := make(map[int]bool)
	var citations []spreadDuplicate
	for i, disposition := range rv.Dispositions {
		if disposition != review.ArchitectureFollowUp || checks[i].Holds == "no" {
			continue
		}
		number := i + 1
		for duplicateOf[number].Finding != 0 {
			number = duplicateOf[number].Finding
		}
		citation := duplicateOf[number]
		if citation.Key == "" && citation.Issue == 0 {
			architecture[number] = true
			continue
		}
		// Compare the spread correction to the verified finding. The
		// checker's citation identifies where that work is covered.
		member := []reviewDraftMember{{number: i + 1, finding: found.Findings[i].verified(checks[i], disposition)}}
		section, _ := reviewDraftSection(cfg.Intake.RequiredSection, member)
		draft := renderReviewDraft(cfg, rv.Generation, section, member)
		coverage := spreadDuplicate{text: reviewDraftText(draft), issue: citation.Issue}
		if citation.Key != "" {
			coverage.draft = slices.Index(authorKeys, citation.Key) + 1
		}
		citations = append(citations, coverage)
	}
	var drafts []filing.Draft
	var covers []spreadDuplicate
	for _, issue := range planned {
		drafts = append(drafts, issue.draft)
		if slices.ContainsFunc(issue.members, func(number int) bool {
			return architecture[number]
		}) {
			covers = append(covers, spreadDuplicate{text: reviewDraftText(issue.draft), draft: len(author) + len(drafts)})
		}
	}
	if rv.Verdict == review.Approve && found.OpenDecision != "" {
		drafts = append(drafts, renderReviewDecision(cfg, rv.Generation, found.OpenDecision))
	}
	return appendReviewDrafts(author, drafts), append(covers, citations...)
}

func reviewDraftText(draft filing.Draft) issues.Text {
	return issues.Text{Title: draft.Title.Markdown(), Body: draft.Body.Markdown()}
}

type plannedReviewIssue struct {
	members   []int
	splitFrom []int
	draft     filing.Draft
}

type reviewDraftMember struct {
	number  int
	finding findingResult
}

func fileableFinding(disposition review.Disposition, check checkedFinding) bool {
	return check.Holds != "no" && (disposition == review.FollowUp || disposition == review.ArchitectureFollowUp)
}

func planReviewFollowups(cfg target.Config, rv Review, found reviewerResult, checks []checkedFinding, authorKeys []string) ([]plannedReviewIssue, map[int]roles.DuplicateCitation) {
	var groups [][]reviewDraftMember
	groupIndex := make(map[string]int)
	represented := make(map[int]bool)
	duplicates := make(map[int]roles.DuplicateCitation)
	for i, disposition := range rv.Dispositions {
		check := checks[i]
		if !fileableFinding(disposition, check) {
			continue
		}
		number := i + 1
		represented[number] = true
		cited := roles.ParseDuplicate(check.Duplicate)
		if cited.Finding != 0 && cited.Finding < number && represented[cited.Finding] ||
			!rv.Spike && cited.Key != "" && slices.Contains(authorKeys, cited.Key) ||
			cited.Issue != 0 && (rv.OpenIssuesAtFiling == nil || slices.Contains(rv.OpenIssuesAtFiling, cited.Issue)) {
			duplicates[number] = cited
			continue
		}
		group, exists := groupIndex[check.Group]
		if !exists {
			group = len(groups)
			groups = append(groups, nil)
			if strings.TrimSpace(check.Group) != "" {
				groupIndex[check.Group] = group
			}
		}
		groups[group] = append(groups[group], reviewDraftMember{
			number:  number,
			finding: found.Findings[i].verified(check, disposition),
		})
	}
	var planned []plannedReviewIssue
	for _, group := range groups {
		numbers := make([]int, len(group))
		for i, member := range group {
			numbers[i] = member.number
		}
		for start := 0; start < len(group); {
			section, count := reviewDraftSection(cfg.Intake.RequiredSection, group[start:])
			end := start + count
			planned = append(planned, plannedReviewIssue{
				members:   numbers[start:end],
				splitFrom: slices.Concat(numbers[:start], numbers[end:]),
				draft:     renderReviewDraft(cfg, rv.Generation, section, group[start:end]),
			})
			start = end
		}
	}
	slices.SortFunc(planned, func(a, b plannedReviewIssue) int { return cmp.Compare(a.members[0], b.members[0]) })
	return planned, duplicates
}

// reviewDraftSection fits the longest prefix of members, preserving order.
func reviewDraftSection(label string, members []reviewDraftMember) (string, int) {
	var section strings.Builder
	heading := field.Neutralise("**" + label + ":**\n")
	section.WriteString(heading)
	room := field.ProseCap - utf8.RuneCountInString(heading)
	for i, member := range members {
		f := member.finding
		var locations []string
		for _, at := range siteLocations(append([]resultSite{f.At}, f.Elsewhere...)) {
			locations = append(locations, github.RenderLocation(at))
		}
		criterion := field.Neutralise("\n- " + strings.TrimSpace(f.DoneWhen))
		const sitePrefix = " (Sites: "
		sites := field.Neutralise(strings.Join(locations, ", "))
		fixed := utf8.RuneCountInString(criterion) + len(sitePrefix) + len(")")
		size := fixed + utf8.RuneCountInString(sites)
		if size > room {
			if i > 0 {
				return section.String(), i
			}
			// A single member can overflow on sites alone. Keep its criterion.
			section.WriteString(criterion + sitePrefix + reviewDraftExcerpt(sites, room-fixed) + ")")
			return section.String(), 1
		}
		section.WriteString(criterion + sitePrefix + sites + ")")
		room -= size
	}
	return section.String(), len(members)
}

// Deliberate duplication: findingDraft in kindling/internal/control/jobs/review/judge.go
// also renders grouped findings, and its judgeReview and duplicateCoverage
// mirror planReviewFollowups. Here we split to fit the body cap and set priority
// and defect. Kindling refuses an oversized draft and sets
// KindlingChange. Join if Kindling needs to split groups or a third caller
// renders grouped findings.
func renderReviewDraft(cfg target.Config, generation int64, section string, members []reviewDraftMember) filing.Draft {
	var prose []string
	var architecture, defect bool
	for _, member := range members {
		f := member.finding
		prose = append(prose, f.Effect, f.Evidence)
		architecture = architecture || f.Disposition == review.ArchitectureFollowUp
		defect = defect || f.Question == string(review.Defect)
	}
	priority := cfg.Priority.FoundWorkOption()
	if second := cfg.Priority.Option(2); architecture && second != "" {
		priority = second
	}
	first := members[0]
	return filing.Draft{
		Key:      fmt.Sprintf("review-%d-finding-%d", generation, first.number),
		Title:    reviewLine(first.finding.Title),
		Body:     reviewDraftBody(section, prose...),
		Kind:     "task",
		Defect:   defect,
		Priority: priority,
	}
}

func renderReviewDecision(cfg target.Config, generation int64, decision string) filing.Draft {
	const titlePrefix = "Decide: "
	title := titlePrefix + reviewDraftExcerpt(strings.Join(strings.Fields(decision), " "), field.LineCap-len(titlePrefix))
	criterion := fmt.Sprintf("**%s:** A design records the decision and its reason.", cfg.Intake.RequiredSection)
	return filing.Draft{
		Key:      fmt.Sprintf("review-%d-decision", generation),
		Title:    reviewLine(title),
		Body:     reviewDraftBody(field.Neutralise(criterion), decision),
		Kind:     "design",
		Priority: cfg.Priority.FoundWorkOption(),
	}
}

const (
	draftQuotePrefix    = "> "
	draftParagraphBreak = "\n\n"
)

func draftQuoteBudget(section string, parts int) int {
	return (field.ProseCap-utf8.RuneCountInString(section))/parts - len(draftParagraphBreak)
}

func reviewDraftBody(section string, prose ...string) field.Prose {
	// The section already fits. Share the remaining space across the quotes.
	var body strings.Builder
	budget := draftQuoteBudget(section, len(prose))
	for _, value := range prose {
		value = strings.TrimSpace(value)
		if value != "" && budget > utf8.RuneCountInString("> …") {
			quote := draftQuotePrefix + strings.ReplaceAll(field.Neutralise(value), "\n", "\n"+draftQuotePrefix)
			body.WriteString(reviewDraftExcerpt(quote, budget))
			body.WriteString(draftParagraphBreak)
		}
	}
	body.WriteString(section)
	return reviewProse(body.String())
}

func reviewDraftExcerpt(text string, limit int) string {
	const ellipsis = "…"
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	if limit <= 0 {
		return ""
	}
	return strings.TrimRight(string([]rune(text)[:limit-1]), " \t\n") + ellipsis
}
