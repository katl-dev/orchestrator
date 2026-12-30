package control

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/roles"
)

type scoutResult struct {
	Searched   []string          `json:"searched"`
	Candidates []issue.Candidate `json:"candidates"`
}

type archResult struct {
	Status        string               `json:"status"`
	More          string               `json:"more"`
	Summary       string               `json:"summary"`
	Instances     []issue.Instance     `json:"instances"`
	SpreadAnswers []roles.SpreadAnswer `json:"spread_answers"`
}

const (
	decisionLeave       = "leave"
	decisionConsolidate = "consolidate"
	decisionIssue       = "issue"
	maxScoutRangeLines  = 40
)

func validRange(r issue.Range, lines int) bool {
	return filepath.IsLocal(r.Path) && r.Line >= 1 && r.Lines >= 1 && r.Lines <= maxScoutRangeLines && r.Line <= lines-r.Lines+1
}

// currentRange maps a cited range onto head and refuses one that grew past
// the scout limit.
func currentRange(shifts gitws.LineChanges, r issue.Range) (issue.Range, bool) {
	line, count, ok := gitdiff.TranslateRange(r.Line, r.Lines, shifts[r.Path])
	if !ok {
		return issue.Range{}, false
	}
	r.Line, r.Lines = line, count
	return r, r.Lines <= maxScoutRangeLines
}

func currentLocations(shifts gitws.LineChanges, old []issue.Location) []issue.Location {
	var current []issue.Location
	for _, at := range old {
		r, ok := currentRange(shifts, issue.Range{Path: at.Path, Line: at.Line, Lines: 1})
		if ok {
			current = append(current, issue.Location{Path: r.Path, Line: r.Line})
		}
	}
	return current
}

// excerpt returns the cited lines of a file at rev.
func excerpt(ctx context.Context, w *gitws.Workspace, rev string, r issue.Range) (string, error) {
	lines, found, err := w.BlobLines(ctx, rev, r.Path)
	if err != nil {
		return "", err
	}
	if !found || !validRange(r, len(lines)) {
		return "", fmt.Errorf("range %s:%d (%d lines) is outside the file", r.Path, r.Line, r.Lines)
	}
	return strings.Join(lines[r.Line-1:r.Line-1+r.Lines], ""), nil
}

func validLocation(at issue.Location, lines map[string]int) bool {
	return filepath.IsLocal(at.Path) && at.Line >= 1 && at.Line <= lines[at.Path]
}

func singleLine(text string) bool {
	return strings.TrimSpace(text) != "" && !strings.ContainsAny(text, "\r\n")
}

func validateCandidates(lines map[string]int, added map[string]map[int]bool, docs map[string]bool, candidates []issue.Candidate) (kept []issue.Candidate, problems []string) {
	if len(candidates) == 0 {
		return candidates, nil
	}
	if len(candidates) > 15 {
		return nil, []string{"candidates: report at most fifteen"}
	}
	const badRange = ": use a range of 1 to 40 lines inside the file"
	var siteProblems []string
	cited := map[string]bool{}
	for i, c := range candidates {
		field := fmt.Sprintf("candidates[%d]", i)
		cited[c.Added.Path] = true
		if !validRange(c.Added, lines[c.Added.Path]) {
			problems = append(problems, field+".added"+badRange)
		} else if !rangeHasLine(c.Added, added[c.Added.Path], true) {
			problems = append(problems, field+".added: the range must include an added line")
		}
		if !singleLine(c.Does) {
			problems = append(problems, field+".does: describe the responsibility in one line")
		}
		if len(c.Sites) < 1 || len(c.Sites) > 5 {
			problems = append(problems, field+".sites: report one to five sites")
		}
		if len(c.Designs) > 3 {
			problems = append(problems, field+".designs: report at most three design locations")
		}
		for j, at := range c.Designs {
			cited[at.Path] = true
			if !docs[at.Path] || !validLocation(at, lines) {
				problems = append(problems, fmt.Sprintf("%s.designs[%d]: cite an existing line in configured documentation", field, j))
			}
		}
		var sites []issue.Site
		for j, site := range c.Sites {
			field := fmt.Sprintf("%s.sites[%d]", field, j)
			cited[site.At.Path] = true
			if !validRange(site.At, lines[site.At.Path]) {
				problems = append(problems, field+".at"+badRange)
			} else {
				before := len(siteProblems)
				if !rangeHasLine(site.At, added[site.At.Path], false) {
					siteProblems = append(siteProblems, field+".at: the site must include a line the change did not add")
				}
				if site.At.Overlaps(c.Added) {
					siteProblems = append(siteProblems, field+".at: the site must not overlap the candidate's added range")
				}
				if len(siteProblems) == before {
					sites = append(sites, site)
				}
			}
			if !singleLine(site.Does) || !singleLine(site.Used) || !singleLine(site.Differs) {
				problems = append(problems, field+": does, used and differs each need one line")
			}
			if len(site.Callers) > 5 {
				problems = append(problems, field+".callers: report at most five callers")
			}
			for k, at := range site.Callers {
				cited[at.Path] = true
				if !validLocation(at, lines) {
					problems = append(problems, fmt.Sprintf("%s.callers[%d]: cite an existing line", field, k))
				}
			}
		}
		if len(sites) > 0 {
			c.Sites = sites
			kept = append(kept, c)
		}
	}
	if len(problems) == 0 && len(kept) > 0 {
		return kept, nil
	}
	problems = append(problems, siteProblems...)
	if len(siteProblems) > 0 {
		for _, path := range slices.Sorted(maps.Keys(cited)) {
			if ranges := formatAddedRanges(added[path]); ranges != "" {
				problems = append(problems, fmt.Sprintf("added lines in `%s`: %s", path, ranges))
			}
		}
	}
	return nil, problems
}

// A range may include both added and existing lines, so either side may cite it.
func rangeHasLine(r issue.Range, added map[int]bool, wantAdded bool) bool {
	for i := range r.Lines {
		if added[r.Line+i] == wantAdded {
			return true
		}
	}
	return false
}

func formatAddedRanges(added map[int]bool) string {
	var lines []int
	for line, isAdded := range added {
		if isAdded {
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	var ranges []string
	for i := 0; i < len(lines); {
		start, end := lines[i], lines[i]
		i++
		for i < len(lines) && lines[i]-end == 1 {
			end = lines[i]
			i++
		}
		if start == end {
			ranges = append(ranges, fmt.Sprint(start))
		} else {
			ranges = append(ranges, fmt.Sprintf("%d-%d", start, end))
		}
	}
	return strings.Join(ranges, ", ")
}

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
		c.Added, ok = currentRange(shifts, c.Added)
		if !ok {
			return nil, nil
		}
		c.Sites = slices.Clone(c.Sites)
		for j, site := range c.Sites {
			site.At, ok = currentRange(shifts, site.At)
			if !ok {
				return nil, nil
			}
			site.Callers = currentLocations(shifts, site.Callers)
			c.Sites[j] = site
		}
		c.Designs = currentLocations(shifts, c.Designs)
		carried.Candidates[i] = c
	}
	return &carried, nil
}

type instanceCheck struct {
	lines        map[string]int
	added        map[string]map[int]bool
	since        map[string]map[int]bool
	earlier      []issue.Instance
	judgedOnHead []issue.Instance
	sites        []issue.Range
	moreAllowed  bool
}

func validateInstances(v instanceCheck, res archResult) []string {
	switch res.Status {
	case issue.OutcomeMore:
		if !v.moreAllowed {
			return []string{"status: use judged because this head already had a wider search"}
		}
		if !singleLine(res.More) {
			return []string{"more: give one line naming what the scout should look for"}
		}
		return nil
	case "judged":
	default:
		return []string{"status: use judged or more"}
	}
	if len(res.Instances) > 10 {
		return []string{"instances: report at most ten"}
	}

	var problems []string
	for i, in := range res.Instances {
		field := fmt.Sprintf("instances[%d]", i)
		repeatsConsolidation := func(old issue.Instance) bool {
			return in.Decision == decisionConsolidate && old.Decision == decisionConsolidate && old.Added.Path == in.Added.Path
		}
		if !validLocation(in.Added, v.lines) || !v.added[in.Added.Path][in.Added.Line] {
			problems = append(problems, field+".added: cite an added line in the head")
		}
		if len(in.Existing) < 1 || len(in.Existing) > 5 {
			problems = append(problems, field+".existing: cite one to five existing locations")
		}
		for j, at := range in.Existing {
			reported := slices.ContainsFunc(v.sites, func(r issue.Range) bool {
				return r.Path == at.Path && at.Line >= r.Line && at.Line-r.Line < r.Lines
			})
			earlier := slices.ContainsFunc(v.earlier, func(old issue.Instance) bool {
				return repeatsConsolidation(old) && slices.Contains(old.Existing, at)
			})
			if !validLocation(at, v.lines) || !reported && !earlier {
				problems = append(problems, fmt.Sprintf("%s.existing[%d]: cite a line within a reported site or use the current location listed for the consolidation you are repeating", field, j))
			}
		}
		if !singleLine(in.What) || strings.TrimSpace(in.Divergence) == "" || strings.TrimSpace(in.Cost) == "" {
			problems = append(problems, field+": name the responsibility, the concrete divergence and the cost")
		}
		if in.Relation != "duplicate" && in.Relation != "similar" {
			problems = append(problems, field+".relation: use duplicate or similar")
		}
		if in.Risk != "none" && in.Risk != "latent" && in.Risk != "present" {
			problems = append(problems, field+".risk: use none, latent or present")
		}
		if in.Reason != "" && !singleLine(in.Reason) {
			problems = append(problems, field+".reason: use one line")
		}
		switch in.Decision {
		case decisionLeave:
			if !singleLine(in.Revisit) || in.Risk == "present" && !singleLine(in.Reason) {
				problems = append(problems, field+": leave needs a revisit condition and a reason when the risk is present")
			}
		case decisionConsolidate, decisionIssue:
			if in.Risk == "none" {
				problems = append(problems, field+".decision: consolidation requires latent or present risk")
			}
		default:
			problems = append(problems, field+".decision: use leave, consolidate or issue")
		}
		if slices.ContainsFunc(v.judgedOnHead, func(old issue.Instance) bool {
			return old.Added == in.Added && (old.Decision != decisionConsolidate || in.Decision != decisionConsolidate)
		}) {
			problems = append(problems, field+".added: this location already has an architectural decision on this head")
		}
		if v.since != nil && !v.since[in.Added.Path][in.Added.Line] && !slices.ContainsFunc(v.earlier, repeatsConsolidation) {
			problems = append(problems, field+".added: omit an entry whose earlier decision still stands. For a new instance, cite the changed responsibility on a line added since the earlier judgment. Repeat a consolidation on the same path only if it still needs to be carried out. If no entries remain, return `status: judged` with `instances: []`.")
		}
	}
	return problems
}

type architectureFollowUp struct {
	draft    issue.Draft
	instance issue.Instance
	head     string
}

// architectureFollowUps takes the last judgment about each added line, even
// when it says to leave the sites apart. Moving a line within the file keeps
// its decision. An author report settles earlier consolidations only.
func architectureFollowUps(attempts []issue.Attempt, head string, scope time.Time, linesAt func(rev, path string) ([]string, error)) ([]architectureFollowUp, error) {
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
		if a.Role == config.RoleImplementer && a.Outcome == issue.OutcomeDone {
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
			if in.Decision != decisionConsolidate && in.Decision != decisionIssue {
				continue
			}
			d := architectureDraft(key, a.Head, in)
			if in.Decision == decisionConsolidate && consolidated[d.Key] {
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

func architectureDraft(key, head string, in issue.Instance) issue.Draft {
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
	title := issue.OneLine(what, 120)
	if title == "" {
		title = "Consolidate a duplicated responsibility"
		what = title
	}
	// The match comment keeps only the Done-when. Put the locations there so
	// the issue that stands for this draft gets the full list of sites.
	criterion := fmt.Sprintf("%s One implementation serves the sites at %s and %s (as of %s).",
		doneWhenHeading, located(in.Added), locations(in.Existing), issue.ShortSHA(head))
	// Leave room for filing's note, origin marker and fixed body text. Give
	// each evidence field space so a long divergence cannot crowd out cost.
	evidenceBytes := max(0, (maxDraftBody-len(issue.Neutralise(criterion)))/4-len("…"))
	evidence := func(text string) string {
		return issue.TruncateBytes(issue.Neutralise(strings.Join(strings.Fields(clean(text)), " ")), evidenceBytes)
	}
	body := fmt.Sprintf("The architectural review identified %s (%s, %s risk).\n\nDivergence: %s\n\nCost: %s\n\nReason: %s\n\n%s",
		evidence(what), in.Relation, in.Risk, evidence(in.Divergence), evidence(in.Cost), evidence(in.Reason), criterion)
	return issue.Draft{
		Key: fmt.Sprintf("architecture-%x", sum[:6]), Title: title, Body: body, Kind: draftTask,
		KindlingChange: answers.MentionsKindling(title, body),
		Areas:          []string{}, After: []int{}, BlockedBy: []int{}, Blocks: []int{},
	}
}

func located(at issue.Location) string {
	return fmt.Sprintf("%s:%d", at.Path, at.Line)
}

func locations(at []issue.Location) string {
	labels := make([]string, 0, len(at))
	for _, place := range at {
		labels = append(labels, located(place))
	}
	return strings.Join(labels, ", ")
}

func writeInstances(b *strings.Builder, instances []issue.Instance) {
	for _, in := range instances {
		fmt.Fprintf(b, "\n- **%s** — %s at %s and %s (%s, %s risk). %s\n  Divergence: %s\n  Cost: %s\n",
			in.Decision, in.What, located(in.Added), locations(in.Existing), in.Relation, in.Risk, in.Reason, in.Divergence, in.Cost)
		if in.Revisit != "" {
			fmt.Fprintf(b, "  Revisit: %s\n", in.Revisit)
		}
	}
}

func renderScoutReport(report issue.ScoutReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Scout report on %s\n\nSearched: %s\n\n%d candidates\n", issue.ShortSHA(report.Head), strings.Join(report.Searched, ", "), len(report.Candidates))
	for _, c := range report.Candidates {
		fmt.Fprintf(&b, "\n- %s:%d (%d lines) — %s\n", c.Added.Path, c.Added.Line, c.Added.Lines, c.Does)
		for _, site := range c.Sites {
			fmt.Fprintf(&b, "  - %s:%d (%d lines) — %s. Used by %s. Difference: %s\n", site.At.Path, site.At.Line, site.At.Lines, site.Does, site.Used, site.Differs)
			if len(site.Callers) > 0 {
				fmt.Fprintf(&b, "    Callers: %s\n", locations(site.Callers))
			}
		}
		if len(c.Designs) > 0 {
			fmt.Fprintf(&b, "  Designs: %s\n", locations(c.Designs))
		}
	}
	return issue.Neutralise(b.String())
}

func renderArchitecture(a issue.Attempt) string {
	if a.ArchRefused() || len(a.SpreadCandidates) > 0 && !a.ArchJudgment() && a.Outcome != issue.OutcomeMore {
		next := "The head goes to the correctness review without it."
		if a.MixedArchReview() {
			next = "The spread candidates remain unjudged. The scout's duplicate candidates retain their normal review policy."
		}
		return issue.Neutralise(fmt.Sprintf("Architectural review on %s did not complete: %s %s. %s\n", issue.ShortSHA(a.Head), a.Role, a.Detail, next))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "### Architectural review on %s\n\n", issue.ShortSHA(a.Head))
	if a.Outcome == issue.OutcomeMore {
		fmt.Fprintf(&b, "Wider search requested: %s\n", a.Detail)
	} else {
		fmt.Fprintln(&b, a.Detail)
		writeInstances(&b, a.Instances)
		writeSpreadAnswers(&b, a)
		writeDiscardedSites(&b, a.SpreadDiscarded)
	}
	return issue.Neutralise(b.String())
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

// previewArchitectureDrafts is what merging the head would file from its
// architectural judgments, for a review to count.
func (s *Kindling) previewArchitectureDrafts(ctx context.Context, o *issue.Snapshot) ([]issue.Draft, error) {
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
