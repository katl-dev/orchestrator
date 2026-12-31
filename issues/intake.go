package issues

import (
	"cmp"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/katl-dev/orchestrator/field"
)

type Choice string

const (
	ChoiceDuplicate  Choice = "duplicate"
	ChoiceDistinct   Choice = "distinct"
	ChoiceRecurrence Choice = "recurrence"
	ChoiceUnrelated  Choice = "unrelated"
)

type Issue struct {
	Text
	Number int   `json:"number"`
	Closed bool  `json:"closed"`
	Recent bool  `json:"recent,omitempty"` // Include this closed issue in the scorer's corpus.
	Bug    bool  `json:"bug"`              // It carries a bug label.
	For    int   `json:"for"`              // The source issue from the origin marker, or zero.
	Parent int   `json:"parent"`           // Zero for no parent.
	Audits []int `json:"audits"`           // The bugs an audit covers.
}

type Config struct {
	RequiredSection string  `toml:"required_section" json:"required_section"`
	MatchFloor      float64 `toml:"match_floor" json:"match_floor"`
	StrongFloor     float64 `toml:"strong_floor" json:"strong_floor"`
}

type Draft struct {
	Text
	Kind   string `json:"kind"`   // One of seter's four kinds.
	Defect bool   `json:"defect"` // The draft reports a defect in merged code, whatever its kind.
	For    int    `json:"for"`
	Parent int    `json:"parent"`
	// PreferParent compares siblings first without excluding them from intake.
	PreferParent int `json:"-"`
}

const (
	kindTask   = "task"
	kindDesign = "design"
	kindSpike  = "spike"
	kindEpic   = "epic"
)

// draftKinds are the kinds of issue seter files. A target's labels for them are
// configured separately ([labels] in its configuration).
var draftKinds = []string{kindTask, kindDesign, kindSpike, kindEpic}

type Decision struct {
	Number int    `json:"issue"`
	Choice Choice `json:"choice"`
	Reason string `json:"reason,omitempty"`
}

type Audit struct {
	Number  int   `json:"number"`  // Zero opens a new audit.
	Earlier []int `json:"earlier"` // At least two earlier bugs, in ascending order.
}

type Outcome struct {
	File      bool       `json:"file"`
	Use       int        `json:"use"`
	Refused   string     `json:"refused"`
	Pending   []Match    `json:"pending"`
	Reasons   []Decision `json:"reasons"` // Non-duplicate decisions, strongest match first.
	Audit     *Audit     `json:"audit"`
	Resembles int        `json:"resembles,omitempty"`
}

// Intake evaluates drafts against a snapshot of the target's issues.
type Intake struct {
	cfg    Config
	issues map[int]Issue
	scorer *Scorer
}

// NewIntake indexes the snapshot and builds the scorer's corpus.
// Copied from katl-dev/katl cmd/katl-queue/issueintake.go at bd9e9acf.
func NewIntake(cfg Config, corpus []Issue) *Intake {
	cfg.MatchFloor = cmp.Or(cfg.MatchFloor, MatchFloor)
	cfg.StrongFloor = cmp.Or(cfg.StrongFloor, StrongFloor)

	index := make(map[int]Issue, len(corpus))
	texts := make(map[int]Text, len(corpus))
	for _, issue := range corpus {
		issue.Audits = slices.Clone(issue.Audits)
		index[issue.Number] = issue
		if !issue.Closed || issue.Recent || (issue.Bug && len(issue.Audits) == 0) || issue.For != 0 {
			texts[issue.Number] = issue.Text
		}
	}
	return &Intake{cfg: cfg, issues: index, scorer: NewScorer(texts)}
}

// Rank reports matches at the match floor or above, including identical text.
// A nonpositive limit reports every match at that floor.
func (in *Intake) Rank(t Text, limit int) []Match {
	var ranked []Match
	for _, match := range in.scorer.Rank(t, -1) {
		if match.strongAt(in.cfg.MatchFloor) {
			ranked = append(ranked, match)
			if len(ranked) == limit {
				break
			}
		}
	}
	return ranked
}

func (in *Intake) strongMatches(d Draft, ranked []Match) []Match {
	var strong []Match
	for _, match := range ranked {
		if match.strongAt(in.cfg.StrongFloor) && !issueFamily(d.Parent, in.issues[match.Number]) {
			strong = append(strong, match)
		}
	}
	if d.PreferParent != 0 {
		slices.SortStableFunc(strong, func(a, b Match) int {
			order := func(m Match) int {
				if in.issues[m.Number].Parent == d.PreferParent {
					return 0
				}
				return 1
			}
			return cmp.Compare(order(a), order(b))
		})
	}
	return strong
}

// StrongOpenIssues returns the draft's strong open matches, strongest first.
func (in *Intake) StrongOpenIssues(d Draft) []Issue {
	var open []Issue
	for _, match := range in.strongMatches(d, in.scorer.Rank(d.Text, -1)) {
		if issue := in.issues[match.Number]; !issue.Closed {
			open = append(open, issue)
		}
	}
	return open
}

// Copied from katl-dev/katl cmd/katl-queue/issueintake.go at bd9e9acf.
func issueFamily(parent int, target Issue) bool {
	return parent != 0 && (parent == target.Number || parent == target.Parent)
}

// Decide validates decisions and returns the draft's filing outcome.
// The strong-match loop is copied from katl-dev/katl cmd/katl-queue/issueintake.go at bd9e9acf.
func (in *Intake) Decide(d Draft, decisions []Decision) (Outcome, error) {
	if !slices.Contains(draftKinds, d.Kind) {
		return Outcome{Refused: fmt.Sprintf("unknown issue kind %q", d.Kind)}, nil
	}
	if in.cfg.RequiredSection != "" && !HasSection(d.Body, in.cfg.RequiredSection) {
		return Outcome{Refused: fmt.Sprintf("draft needs a nonempty %q section", in.cfg.RequiredSection)}, nil
	}

	ranked := in.scorer.Rank(d.Text, -1)
	strong := in.strongMatches(d, ranked)
	for _, match := range strong {
		target := in.issues[match.Number]
		if d.For != 0 && target.Closed && target.For == d.For {
			return Outcome{Refused: fmt.Sprintf("draft strongly matches closed issue #%d already filed for #%d", target.Number, d.For)}, nil
		}
	}

	isBug := d.Defect
	byNumber, err := in.validateDecisions(decisions, strong, isBug)
	if err != nil {
		return Outcome{}, err
	}

	// Identical open text stands for the draft even within its family.
	var identical int
	for _, match := range ranked {
		if !match.Identical {
			break
		}
		target := in.issues[match.Number]
		if !target.Closed {
			if d.PreferParent == 0 || target.Parent == d.PreferParent {
				return Outcome{Use: match.Number}, nil
			}
			if identical == 0 {
				identical = match.Number
			}
		}
	}
	if identical != 0 {
		return Outcome{Use: identical}, nil
	}

	var pending []Match
	var reasons []Decision
	var earlier []int
	for _, match := range strong {
		target := in.issues[match.Number]
		decision, ok := byNumber[match.Number]
		if !ok {
			if !target.Closed || (isBug && target.Bug) {
				pending = append(pending, match)
			}
			continue
		}
		if decision.Choice == ChoiceDuplicate {
			return Outcome{Use: match.Number}, nil
		}
		reasons = append(reasons, decision)
		if decision.Choice == ChoiceRecurrence {
			earlier = append(earlier, decision.Number)
		}
	}
	if len(pending) > 0 {
		return Outcome{Pending: pending}, nil
	}

	var audit *Audit
	if len(earlier) >= 2 {
		number, err := in.findAudit(earlier)
		if err != nil {
			return Outcome{Refused: err.Error()}, nil
		}
		slices.Sort(earlier)
		audit = &Audit{Number: number, Earlier: earlier}
	}
	outcome := Outcome{File: true, Reasons: reasons, Audit: audit}
	if len(strong) > 0 && in.issues[strong[0].Number].Closed {
		outcome.Resembles = strong[0].Number
	}
	return outcome, nil
}

func (in *Intake) validateDecisions(decisions []Decision, strong []Match, isBug bool) (map[int]Decision, error) {
	byNumber := make(map[int]Decision, len(decisions))
	for _, decision := range decisions {
		number := decision.Number
		if !slices.ContainsFunc(strong, func(match Match) bool { return match.Number == number }) {
			return nil, fmt.Errorf("decision for issue #%d must name a strong match outside the draft's family", number)
		}
		if _, exists := byNumber[number]; exists {
			return nil, fmt.Errorf("issue #%d has more than one decision", number)
		}

		target := in.issues[number]
		switch decision.Choice {
		case ChoiceDuplicate, ChoiceDistinct:
			if target.Closed {
				return nil, fmt.Errorf("decision %q for issue #%d requires an open issue", decision.Choice, number)
			}
			if decision.Choice == ChoiceDistinct && isBug && target.Bug {
				return nil, fmt.Errorf("decision for bug #%d must be duplicate, recurrence or unrelated", number)
			}
		case ChoiceRecurrence, ChoiceUnrelated:
			if !isBug || !target.Bug {
				return nil, fmt.Errorf("decision %q for issue #%d requires both issues to be bugs", decision.Choice, number)
			}
		default:
			return nil, fmt.Errorf("unknown decision %q for issue #%d", decision.Choice, number)
		}
		if (decision.Choice == ChoiceDistinct || decision.Choice == ChoiceUnrelated) && strings.TrimSpace(decision.Reason) == "" {
			return nil, fmt.Errorf("decision %q for issue #%d requires a reason", decision.Choice, number)
		}
		byNumber[number] = decision
	}
	return byNumber, nil
}

// Default uses the strongest open match, or classifies the closed bug matches
// as recurrences when there is no strong open match.
//
// Deliberate duplication: Duplicate is kindling's ask-no-model default and
// prefers a near match at the fixed floor. Join them if kindling's measures
// call for moving filing onto Intake.
func (in *Intake) Default(d Draft) []Decision {
	isBug := d.Defect
	var recurrences []Decision
	for _, match := range in.strongMatches(d, in.scorer.Rank(d.Text, -1)) {
		target := in.issues[match.Number]
		if !target.Closed {
			return []Decision{{Number: target.Number, Choice: ChoiceDuplicate}}
		}
		if isBug && target.Bug {
			recurrences = append(recurrences, Decision{Number: target.Number, Choice: ChoiceRecurrence})
		}
	}
	return recurrences
}

// Copied from katl-dev/katl cmd/katl-queue/issuereport.go at bd9e9acf.
func (in *Intake) findAudit(earlier []int) (int, error) {
	var found []int
	for number, audit := range in.issues {
		// A single audited bug identifies the audit for the whole recurrence.
		if slices.ContainsFunc(earlier, func(bug int) bool { return slices.Contains(audit.Audits, bug) }) {
			found = append(found, number)
		}
	}
	switch len(found) {
	case 0:
		return 0, nil
	case 1:
		if in.issues[found[0]].Closed {
			return 0, fmt.Errorf("recurrence audit #%d is closed; reopen it", found[0])
		}
		return found[0], nil
	default:
		slices.Sort(found)
		refs := make([]string, 0, len(found))
		for _, number := range found {
			refs = append(refs, fmt.Sprintf("#%d", number))
		}
		return 0, fmt.Errorf("multiple audits already cover the failure class (%s); reconcile them", strings.Join(refs, ", "))
	}
}

var draftKeyPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidDraftKey checks the stable key used to identify a draft on replay.
func ValidDraftKey(key string) bool {
	return len(key) <= 64 && draftKeyPattern.MatchString(key)
}

var (
	issueHeading   = regexp.MustCompile(`^#{1,6}[ \t]+(.+)`)
	issueBoldLabel = regexp.MustCompile(`^\*\*[^*]+:\*\*`)
	issueListItem  = regexp.MustCompile(`^(?:[-*+]|[0-9]+[.)])(?:[ \t]+(?:\[[ xX]\](?:[ \t]+|$))?|$)`)
)

// FirstParagraph returns the first paragraph after any leading headings.
func FirstParagraph(body string) string {
	var lines []string
	for line := range strings.Lines(body) {
		line = strings.TrimSpace(line)
		if line == "" || issueHeading.MatchString(line) {
			if len(lines) != 0 {
				break
			}
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, " ")
}

// HasSection reports whether the named section has content outside fenced code.
// Copied from katl-dev/katl cmd/katl-queue/issueintake.go at bd9e9acf.
func HasSection(body, name string) bool {
	_, ok := Section(body, name)
	return ok
}

// Section reads the named section up to the next heading or different bold
// label. It preserves the text following the marker, including line breaks and
// fenced code, but only unfenced content satisfies the section requirement.
func Section(body, name string) (text string, ok bool) {
	_, text, ok = SectionWithPrefix(body, name)
	return text, ok
}

// SectionWithPrefix returns the text preceding the section's marker line as
// well as its content and validity, using the same rules as Section.
func SectionWithPrefix(body, name string) (prefix, text string, ok bool) {
	s := readSection(body, name)
	return s.prefix, s.text, s.ok
}

type issueSection struct {
	prefix   string
	text     string
	ok       bool
	criteria []issueCriterion
}

type issueCriterion struct {
	text string // unfenced text with whitespace folded
	list bool
}

func readSection(body, name string) issueSection {
	marker := "**" + name + ":**"
	var s issueSection
	var section, criteria strings.Builder
	var listItem bool
	endCriteria := func() {
		if text := criterionText(criteria.String()); hasCriteriaText(text) {
			s.criteria = append(s.criteria, issueCriterion{text: text, list: listItem})
		}
		criteria.Reset()
		listItem = false
	}
	inSection := false
	offset := 0
	for line := range issueLines(body) {
		lineStart := offset
		offset += len(line.raw)
		if line.fenced {
			if inSection {
				section.WriteString(line.raw)
				endCriteria()
			}
			continue
		}
		if heading := issueHeading.FindStringSubmatch(line.trimmed); heading != nil {
			if inSection {
				break
			}
			if strings.EqualFold(strings.Trim(heading[1], " #"), name) {
				inSection = true
				s.prefix = body[:lineStart]
				// Retain the heading's line break so the section can follow a bold marker.
				section.WriteString(line.raw[len(strings.TrimRight(line.raw, "\r\n")):])
			}
			continue
		}
		criterion := line.raw
		if rest, found := strings.CutPrefix(line.trimmed, marker); found {
			endCriteria()
			criterion = line.raw[strings.Index(line.raw, marker)+len(marker):]
			if !inSection {
				inSection = true
				s.prefix = body[:lineStart]
				line.raw = criterion
			}
			line.trimmed = rest
		} else if inSection && issueBoldLabel.MatchString(line.trimmed) {
			break
		}
		if inSection {
			section.WriteString(line.raw)
			trimmed := strings.TrimSpace(criterion)
			isListItem := issueListItem.MatchString(trimmed)
			if trimmed == "" || isListItem {
				endCriteria()
				listItem = isListItem
			}
			criteria.WriteString(criterion)
			if hasCriteriaText(line.trimmed) {
				s.ok = true
			}
		}
	}
	endCriteria()
	s.text = strings.TrimRightFunc(section.String(), unicode.IsSpace)
	return s
}

// criterionText keeps the wording and punctuation while ignoring list markers
// and line wrapping, including in a quote of the criterion.
func criterionText(text string) string {
	text = issueListItem.ReplaceAllString(strings.TrimSpace(text), "")
	return strings.Join(strings.Fields(text), " ")
}

func hasCriteriaText(text string) bool {
	return strings.Trim(text, "-*+0123456789.) \t\r\n") != ""
}

type issueLine struct {
	raw     string
	trimmed string
	fenced  bool
}

func issueLines(body string) iter.Seq[issueLine] {
	return func(yield func(issueLine) bool) {
		for line := range field.MarkdownLines(body) {
			if !yield(issueLine{raw: line.Text, trimmed: strings.TrimSpace(line.Text), fenced: line.Fence != ""}) {
				return
			}
		}
	}
}
