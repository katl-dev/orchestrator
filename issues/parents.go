package issues

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/internal/githubrepo"
)

// GraphSnapshot holds the tracker facts observed at At for one repository.
type GraphSnapshot struct {
	Repository string           `json:"repository"`
	At         time.Time        `json:"at"`
	Issues     []GraphIssue     `json:"issues"`
	References []GraphReference `json:"references"`
}

type GraphIssue struct {
	Number    int               `json:"number"`
	Title     string            `json:"title"`
	Body      string            `json:"body"`
	Closed    bool              `json:"closed"`
	Type      string            `json:"type"`
	Labels    []string          `json:"labels"`
	Milestone string            `json:"milestone"`
	CreatedAt time.Time         `json:"created_at"`
	Events    []GraphStateEvent `json:"events"`
	SubIssues []GraphSubIssue   `json:"sub_issues"`
	Blockers  []int             `json:"blockers"` // Issue numbers in this repository.
}

type GraphStateEvent struct {
	At     time.Time `json:"at"`
	Closed bool      `json:"closed"` // True for a close, false for a reopen.
}

type GraphSubIssue struct {
	Closed    bool      `json:"closed"`
	ChangedAt time.Time `json:"changed_at"` // Last state change, or creation if there was none.
}

// GraphReference supplies the state of an issue or pull request outside the
// Issues list. A reference is resolved when the issue is closed or the pull
// request is merged.
type GraphReference struct {
	Repository string `json:"repository"`
	Number     int    `json:"number"`
	Resolved   bool   `json:"resolved"`
}

type GraphReport struct {
	Cycles           []Cycle[int]     `json:"cycles"`
	Finished         []GraphFinding   `json:"finished"`
	ConditionsMet    []GraphFinding   `json:"conditions_met"`
	Stalled          []GraphFinding   `json:"stalled"`
	MissingCondition []GraphFinding   `json:"missing_condition"`
	Days             []GraphDay       `json:"days"`
	Milestones       []GraphMilestone `json:"milestones"`
}

type GraphFinding struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
}

type IssueCounts struct {
	Opened int `json:"opened"`
	Closed int `json:"closed"`
	Open   int `json:"open"`
}

type GraphDay struct {
	Date string `json:"date"`
	IssueCounts
}

type GraphMilestone struct {
	Name string `json:"name"`
	IssueCounts
}

const parentStallAge = 7 * 24 * time.Hour

// GraphReferences lists the closure links that need a separate tracker lookup,
// sorted by repository and number.
func GraphReferences(snapshot GraphSnapshot, labels Labels) []GraphReference {
	repository := strings.ToLower(snapshot.Repository)
	local := make(map[int]bool, len(snapshot.Issues))
	for _, issue := range snapshot.Issues {
		local[issue.Number] = true
	}
	missing := map[issueLink]bool{}
	for _, issue := range snapshot.Issues {
		if graphFindingKind(issue, labels) == "" {
			continue
		}
		_, links := closingCondition(issue.Body, repository)
		for _, link := range links {
			if link.repository != repository || !local[link.number] {
				missing[link] = true
			}
		}
	}
	links := slices.SortedFunc(maps.Keys(missing), func(a, b issueLink) int {
		return cmp.Or(cmp.Compare(a.repository, b.repository), cmp.Compare(a.number, b.number))
	})
	refs := make([]GraphReference, 0, len(links))
	for _, link := range links {
		refs = append(refs, GraphReference{Repository: link.repository, Number: link.number})
	}
	return refs
}

func graphFindingKind(issue GraphIssue, labels Labels) string {
	if !issue.Closed {
		kind := labels.Read(issue.Labels, issue.Type).Kind
		if kind == kindDesign || (kind == kindEpic && len(issue.SubIssues) > 0) {
			return kind
		}
	}
	return ""
}

// EvaluateGraph reports cycles among open issues, findings on open parents
// and designs, and activity over days UTC dates ending on the snapshot date.
// Adapted from katl-dev/katl cmd/katl-queue/parents.go.
func EvaluateGraph(snapshot GraphSnapshot, labels Labels, requiredSection string, days int) (GraphReport, error) {
	if snapshot.At.IsZero() || strings.TrimSpace(snapshot.Repository) == "" {
		return GraphReport{}, fmt.Errorf("snapshot requires at and repository")
	}
	now := snapshot.At.UTC()
	today := now.Truncate(24 * time.Hour)
	// Check against year 1 before AddDate so large offsets cannot wrap.
	const secondsPerDay = int64(24 * time.Hour / time.Second)
	if days < 1 || int64(days)-1 > (today.Unix()-(time.Time{}).Unix())/secondsPerDay {
		return GraphReport{}, fmt.Errorf("days falls outside the supported date range")
	}
	start := today.AddDate(0, 0, 1-days)

	repository := strings.ToLower(snapshot.Repository)
	resolved := make(map[issueLink]bool, len(snapshot.References)+len(snapshot.Issues))
	for _, ref := range snapshot.References {
		resolved[issueLink{strings.ToLower(ref.Repository), ref.Number}] = ref.Resolved
	}
	openIssues := make(map[int]bool, len(snapshot.Issues))
	for _, issue := range snapshot.Issues {
		resolved[issueLink{repository, issue.Number}] = issue.Closed
		openIssues[issue.Number] = !issue.Closed
	}

	report := GraphReport{
		Finished:         []GraphFinding{},
		ConditionsMet:    []GraphFinding{},
		Stalled:          []GraphFinding{},
		MissingCondition: []GraphFinding{},
		Days:             make([]GraphDay, 0, days),
		Milestones:       []GraphMilestone{},
	}
	edges := map[int][]int{}
	byDay := map[time.Time]IssueCounts{}
	byMilestone := map[string]IssueCounts{}
	var openBefore int
	for _, issue := range snapshot.Issues {
		before, changes := issueWindow(issue, start, now, byDay)
		openBefore += before
		if openNow := before + changes.Open; openNow != 0 || changes.Opened != 0 || changes.Closed != 0 {
			row := byMilestone[issue.Milestone]
			row.Opened += changes.Opened
			row.Closed += changes.Closed
			row.Open += openNow
			byMilestone[issue.Milestone] = row
		}
		if issue.Closed {
			continue
		}
		for _, blocker := range issue.Blockers {
			if openIssues[blocker] {
				edges[issue.Number] = append(edges[issue.Number], blocker)
			}
		}
		if kind := graphFindingKind(issue, labels); kind != "" {
			report.addFindings(issue, kind == kindEpic, requiredSection, repository, resolved, now)
		}
	}
	report.Cycles = FindStalls(nil, edges, nil).Cycles
	if report.Cycles == nil {
		report.Cycles = []Cycle[int]{}
	}

	open := openBefore
	for day := start; !day.After(today); day = day.AddDate(0, 0, 1) {
		row := byDay[day]
		open += row.Open
		row.Open = open
		report.Days = append(report.Days, GraphDay{Date: day.Format(time.DateOnly), IssueCounts: row})
	}
	for _, name := range slices.Sorted(maps.Keys(byMilestone)) {
		report.Milestones = append(report.Milestones, GraphMilestone{Name: name, IssueCounts: byMilestone[name]})
	}
	for _, findings := range [][]GraphFinding{report.Finished, report.ConditionsMet, report.Stalled, report.MissingCondition} {
		slices.SortFunc(findings, func(a, b GraphFinding) int { return cmp.Compare(a.Number, b.Number) })
	}
	return report, nil
}

func (r *GraphReport) addFindings(issue GraphIssue, parent bool, requiredSection, repository string, resolved map[issueLink]bool, now time.Time) {
	finding := GraphFinding{Number: issue.Number, Title: issue.Title}
	if parent {
		if !slices.ContainsFunc(issue.SubIssues, func(child GraphSubIssue) bool { return !child.Closed }) {
			r.Finished = append(r.Finished, finding)
		}
		cutoff := now.Add(-parentStallAge)
		if !slices.ContainsFunc(issue.SubIssues, func(child GraphSubIssue) bool { return child.ChangedAt.After(cutoff) }) {
			r.Stalled = append(r.Stalled, finding)
		}
	}

	hasLine, links := closingCondition(issue.Body, repository)
	if len(links) > 0 && !slices.ContainsFunc(links, func(link issueLink) bool { return !resolved[link] }) {
		r.ConditionsMet = append(r.ConditionsMet, finding)
	}
	if !hasLine && (requiredSection == "" || !HasSection(issue.Body, requiredSection)) {
		r.MissingCondition = append(r.MissingCondition, finding)
	}
}

type issueLink struct {
	repository string
	number     int
}

var (
	closesWhenLine   = regexp.MustCompile(`(?i)^(?:Closes when:|\*\*Closes when:\*\*)\s*(.*)$`)
	introducedByLine = regexp.MustCompile(`^\*\*Introduced by:\*\* #([0-9]+)$`)
	trackerLink      = regexp.MustCompile(`(?i)https?://` + regexp.QuoteMeta(githubrepo.Host) +
		`/([\w.-]+/[\w.-]+)/(?:issues|pull)/(\d+)\b|(?:\b([\w.-]+/[\w.-]+))?#(\d+)\b`)
)

func closingCondition(body, repository string) (bool, []issueLink) {
	var hasLine bool
	var links []issueLink
	for line := range issueLines(body) {
		if line.fenced {
			continue
		}
		condition := closesWhenLine.FindStringSubmatch(line.trimmed)
		if condition == nil {
			continue
		}
		hasLine = true
		for _, match := range trackerLink.FindAllStringSubmatch(condition[1], -1) {
			number, err := strconv.Atoi(cmp.Or(match[2], match[4]))
			if err == nil && number > 0 {
				repo := strings.ToLower(cmp.Or(match[1], match[3], repository))
				links = append(links, issueLink{repo, number})
			}
		}
	}
	return hasLine, links
}

// IntroducedBy returns the pull request named on the first defect attribution
// line outside a code fence, or zero when the body has no such line.
func IntroducedBy(body string) int {
	for line := range issueLines(body) {
		if line.fenced {
			continue
		}
		match := introducedByLine.FindStringSubmatch(strings.TrimRight(line.raw, "\r\n"))
		if match != nil {
			number, err := strconv.Atoi(match[1])
			if err == nil && number > 0 {
				return number
			}
		}
	}
	return 0
}

// issueWindow rewinds the snapshot state to just before the first UTC date,
// then records the transitions in the window in both the daily and issue totals.
func issueWindow(issue GraphIssue, start, now time.Time, byDay map[time.Time]IssueCounts) (int, IssueCounts) {
	var before int
	var total IssueCounts
	if !issue.Closed {
		before = 1
	}
	record := func(at time.Time, opened, closed, delta int) {
		if at.Before(start) {
			return
		}
		before -= delta
		if at.After(now) {
			return
		}
		day := at.UTC().Truncate(24 * time.Hour)
		row := byDay[day]
		row.Opened += opened
		row.Closed += closed
		row.Open += delta
		byDay[day] = row
		total.Opened += opened
		total.Closed += closed
		total.Open += delta
	}
	record(issue.CreatedAt, 1, 0, 1)
	for _, event := range issue.Events {
		if event.Closed {
			record(event.At, 0, 1, -1)
		} else {
			record(event.At, 0, 0, 1)
		}
	}
	return before, total
}
