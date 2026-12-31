package issues

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/review"
)

// SameOutcome compares two quotes using the same normalization that
// ValidateCeilingSplit applies to the moved outcome.
func SameOutcome(a, b string) bool {
	return criterionText(a) == criterionText(b)
}

// ValidateCeilingSplit checks the transfer of an acceptance criterion from
// the source body to the first part. Callers supply bodies with controller
// metadata removed and check the source revision before writing. The triager
// judges whether the two scopes are independently testable.
func ValidateCeilingSplit(source, part, remainder, movedOutcome, requiredSection string) error {
	outcome := criterionText(movedOutcome)
	if !hasCriteriaText(outcome) {
		return fmt.Errorf("split requires a nonempty moved outcome")
	}
	if slices.Equal(strings.Fields(source), strings.Fields(remainder)) {
		return fmt.Errorf("split leaves the source scope unchanged")
	}
	if !readSection(source, requiredSection).containsOutcome(outcome) {
		return fmt.Errorf("moved outcome must quote the source's %q criteria verbatim", requiredSection)
	}
	if !readSection(part, requiredSection).containsOutcome(outcome) {
		return fmt.Errorf("first part must include the moved outcome in its %q criteria", requiredSection)
	}
	left := readSection(remainder, requiredSection)
	if !left.ok || len(left.criteria) == 0 {
		return fmt.Errorf("remainder must have substantive %q criteria", requiredSection)
	}
	if slices.ContainsFunc(left.criteria, func(criterion issueCriterion) bool {
		return retainsOutcome(criterion.text, outcome)
	}) {
		return fmt.Errorf("remainder must omit the moved outcome from its %q criteria", requiredSection)
	}
	return nil
}

// retainsOutcome looks for a complete item or standalone sentence. A
// substring inside a different outcome is an overlap for the triager to judge.
func retainsOutcome(criterion, outcome string) bool {
	for from := 0; from < len(criterion); {
		index := strings.Index(criterion[from:], outcome)
		if index < 0 {
			return false
		}
		start := from + index
		end := start + len(outcome)
		atStart := start == 0 || start >= 2 && criterion[start-1] == ' ' && sentencePunctuation(criterion[start-2])
		atEnd := end == len(criterion) ||
			criterion[end] == ' ' && sentencePunctuation(outcome[len(outcome)-1]) ||
			sentencePunctuation(criterion[end]) && (end+1 == len(criterion) || criterion[end+1] == ' ')
		if atStart && atEnd {
			return true
		}
		from = start + 1
	}
	return false
}

func sentencePunctuation(b byte) bool {
	return b == '.' || b == '!' || b == '?'
}

func (s issueSection) containsOutcome(outcome string) bool {
	return s.ok && slices.ContainsFunc(s.criteria, func(criterion issueCriterion) bool {
		return strings.Contains(criterion.text, outcome)
	})
}

// AcceptanceItem identifies an unfenced paragraph or list item in source order.
type AcceptanceItem struct {
	Number int
	Text   string
}

// AcceptanceItems supplies the one-based item numbers and normalized text
// that split and replacement accounts must use.
func AcceptanceItems(body, requiredSection string) []AcceptanceItem {
	criteria := readSection(body, requiredSection).criteria
	items := make([]AcceptanceItem, 0, len(criteria))
	for i, criterion := range criteria {
		items = append(items, AcceptanceItem{Number: i + 1, Text: criterion.text})
	}
	return items
}

type ReplacementPart struct {
	Key string
	Draft
	Outcome string
	Design  string
	NoPlan  bool
	// Any requested placement or dependencies are refused. Placement
	// belongs to the caller and the dependency chain comes from list order.
	ParentDraft string
	After       []string
	BlockedBy   []int
	Blocks      []int
}

type ReplacementSpan struct {
	Item    int
	Quote   string
	PartKey string
}

type ReplacementRequirement struct {
	Quote    string
	PartKeys []string
}

type ReplacementRegression struct {
	FindingID string
	PartKey   string
	Case      string
}

type ReplacementAccount struct {
	Parts        []ReplacementPart
	Criteria     []ReplacementSpan
	Requirements []ReplacementRequirement
	Findings     []ReplacementRegression
}

// ReplacementLink makes a later part wait on its immediate predecessor.
type ReplacementLink struct {
	PartKey        string
	PredecessorKey string
}

// SplitDependant is an open direct dependant of the source. A predecessor
// obligation to a later part is a whole-delivery wait.
type SplitDependant struct {
	Number                int
	RequiresWholeDelivery bool
}

type FirstOnlyDependant struct {
	Number int
	Reason string
}

type IssueSplitAccount struct {
	ReplacementAccount
	FirstOnly []FirstOnlyDependant
}

type SplitTransfer struct {
	Dependant int
	PartKey   string
}

type IssueSplitPlan struct {
	Links []ReplacementLink
	// Transfers cover the supplied dependants. Newly observed dependants
	// wait for the last part.
	Transfers []SplitTransfer
}

// ValidateIssueSplit checks a two-task account with the same coverage and
// finding requirements as a reviewed replacement. A source without checked
// blockers has no finding assignments. The caller supplies all open direct
// dependants, including any recorded whole-delivery waits.
func ValidateIssueSplit(source, requiredSection string, filingCap int, current []ScopeFinding, dependants []SplitDependant, account IssueSplitAccount) (IssueSplitPlan, error) {
	if len(account.Parts) != 2 {
		return IssueSplitPlan{}, fmt.Errorf("a split requires exactly two planned tasks")
	}
	links, err := ValidateReplacement(source, requiredSection, filingCap, current, account.ReplacementAccount)
	if err != nil {
		return IssueSplitPlan{}, err
	}

	open := make(map[int]bool, len(dependants))
	for _, dependant := range dependants {
		if _, exists := open[dependant.Number]; exists || dependant.Number <= 0 {
			return IssueSplitPlan{}, fmt.Errorf("invalid or repeated open direct dependant #%d", dependant.Number)
		}
		open[dependant.Number] = dependant.RequiresWholeDelivery
	}
	firstOnly := make(map[int]bool, len(account.FirstOnly))
	for _, dependant := range account.FirstOnly {
		whole, exists := open[dependant.Number]
		if !exists || firstOnly[dependant.Number] {
			return IssueSplitPlan{}, fmt.Errorf("first-only dependant #%d must be a distinct open direct dependant", dependant.Number)
		}
		if whole {
			return IssueSplitPlan{}, fmt.Errorf("dependant #%d must wait for the whole delivery", dependant.Number)
		}
		if _, err := field.NewProse(dependant.Reason, field.ProseCap); err != nil || strings.TrimSpace(dependant.Reason) == "" {
			return IssueSplitPlan{}, fmt.Errorf("first-only dependant #%d needs a valid reason", dependant.Number)
		}
		firstOnly[dependant.Number] = true
	}

	transfers := make([]SplitTransfer, 0, len(dependants))
	for _, dependant := range dependants {
		key := account.Parts[1].Key
		if firstOnly[dependant.Number] {
			key = account.Parts[0].Key
		}
		transfers = append(transfers, SplitTransfer{Dependant: dependant.Number, PartKey: key})
	}
	return IssueSplitPlan{Links: links, Transfers: transfers}, nil
}

const (
	MaxReplacementParts = 8
	MaxFilingGeneration = 2
	MaxSplitDepth       = 2
	MaxFinalLinks       = 4
)

type FilingAction int

const (
	FileOther FilingAction = iota
	FilePrerequisite
	FileObsoleteClosureDraft
	FileSplitPart
	FileReviewedReplacementPart
)

// FilingOrigin holds the bounds inherited by a filed issue. Readers translate
// legacy terminal markers to MaxSplitDepth. Other origins with no recorded
// depth start at zero.
type FilingOrigin struct {
	Generation int `json:"generation"`
	SplitDepth int `json:"split_depth"`
}

// DivisionAllowance is the allowance at grant, before accounting for the
// attempt itself. Applying a recorded decision uses that same allowance.
type DivisionAllowance struct {
	OrdinarySlotsRemaining int
	FinalLinksUsed         int
}

// DeriveFilingOrigin checks the chain and division bounds and returns the
// origin for each issue filed by action. Controllers check evidence and
// record grants separately. Both children of a split use the returned origin.
func DeriveFilingOrigin(action FilingAction, source FilingOrigin, allowance DivisionAllowance) (FilingOrigin, error) {
	if action == FileOther {
		return FilingOrigin{}, nil
	}
	if source.Generation < 0 || source.Generation > MaxFilingGeneration {
		return FilingOrigin{}, fmt.Errorf("invalid filing generation %d", source.Generation)
	}
	switch action {
	case FilePrerequisite, FileObsoleteClosureDraft:
		if source.Generation == MaxFilingGeneration {
			return FilingOrigin{}, fmt.Errorf("filing generation %d has reached its limit", source.Generation)
		}
		return FilingOrigin{Generation: source.Generation + 1}, nil
	case FileSplitPart, FileReviewedReplacementPart:
		if source.SplitDepth < 0 || source.SplitDepth >= MaxSplitDepth {
			return FilingOrigin{}, fmt.Errorf("split depth %d does not permit division", source.SplitDepth)
		}
		if allowance.OrdinarySlotsRemaining <= 0 {
			return FilingOrigin{}, fmt.Errorf("no ordinary triage slot remains for division")
		}
		if allowance.FinalLinksUsed >= MaxFinalLinks {
			return FilingOrigin{}, fmt.Errorf("final link allowance of %d is exhausted", MaxFinalLinks)
		}
		if action == FileSplitPart {
			return FilingOrigin{Generation: source.Generation, SplitDepth: source.SplitDepth + 1}, nil
		}
		if source.Generation == MaxFilingGeneration {
			return FilingOrigin{Generation: source.Generation, SplitDepth: MaxSplitDepth}, nil
		}
		return FilingOrigin{Generation: source.Generation + 1}, nil
	default:
		return FilingOrigin{}, fmt.Errorf("unknown filing action %d", action)
	}
}

// ValidateReplacement checks an ordered replacement account against the
// admitted source and checked review. The Triager judges independence,
// completeness outside the acceptance section, and whether scope is narrowed.
func ValidateReplacement(source, requiredSection string, filingCap int, current []ScopeFinding, account ReplacementAccount) ([]ReplacementLink, error) {
	limit := min(MaxReplacementParts, filingCap)
	if limit < 2 {
		return nil, fmt.Errorf("filing cap must allow at least two replacement parts")
	}
	if len(account.Parts) < 2 || len(account.Parts) > limit {
		return nil, fmt.Errorf("expected between 2 and %d replacement parts", limit)
	}
	parts := make(map[string]issueSection, len(account.Parts))
	for _, part := range account.Parts {
		if _, exists := parts[part.Key]; exists || !ValidDraftKey(part.Key) {
			return nil, fmt.Errorf("invalid or repeated replacement part key %q", part.Key)
		}
		if part.Kind != kindTask || part.NoPlan {
			return nil, fmt.Errorf("replacement part %q must be a planned task", part.Key)
		}
		if part.Parent != 0 || part.For != 0 || part.ParentDraft != "" ||
			len(part.After) != 0 || len(part.BlockedBy) != 0 || len(part.Blocks) != 0 {
			return nil, fmt.Errorf("replacement part %q supplies placement or dependencies", part.Key)
		}
		if _, err := field.NewLine(part.Title, field.LineCap); err != nil {
			return nil, fmt.Errorf("replacement part %q title: %w", part.Key, err)
		}
		if strings.TrimSpace(part.Title) == "" {
			return nil, fmt.Errorf("replacement part %q needs a title", part.Key)
		}
		if _, err := field.NewProse(part.Body, field.ProseCap); err != nil {
			return nil, fmt.Errorf("replacement part %q body: %w", part.Key, err)
		}
		section := readSection(part.Body, requiredSection)
		if !substantive(part.Outcome) || len(section.criteria) == 0 {
			return nil, fmt.Errorf("replacement part %q needs a substantive outcome and acceptance criteria", part.Key)
		}
		if _, err := field.NewLine(part.Design, field.LineCap); err != nil || !hasCriteriaText(strings.TrimSpace(part.Design)) {
			return nil, fmt.Errorf("replacement part %q needs a design reference", part.Key)
		}
		parts[part.Key] = section
	}
	if err := validateReplacementCriteria(readSection(source, requiredSection).criteria, parts, account.Criteria); err != nil {
		return nil, err
	}
	if err := validateReplacementRequirements(source, account.Parts, account.Requirements); err != nil {
		return nil, err
	}
	if err := validateReplacementRegressions(current, parts, account.Findings); err != nil {
		return nil, err
	}

	links := make([]ReplacementLink, 0, len(account.Parts)-1)
	for i := 1; i < len(account.Parts); i++ {
		links = append(links, ReplacementLink{
			PartKey:        account.Parts[i].Key,
			PredecessorKey: account.Parts[i-1].Key,
		})
	}
	return links, nil
}

func validateReplacementCriteria(criteria []issueCriterion, parts map[string]issueSection, spans []ReplacementSpan) error {
	outcomes := make(map[string]bool, len(parts))
	keys := slices.Sorted(maps.Keys(parts))
	var leadInOwner string
	for i, criterion := range criteria {
		item := i + 1
		// A prose introduction ending in a colon belongs with the first
		// list outcome it introduces. Other shared conditions need judgment.
		leadIn := !criterion.list && strings.HasSuffix(criterion.text, ":") &&
			item < len(criteria) && criteria[item].list
		var quotes []string
		for len(spans) > 0 && spans[0].Item == item {
			span := spans[0]
			spans = spans[1:]
			quote := criterionText(span.Quote)
			if !hasCriteriaText(quote) {
				return fmt.Errorf("acceptance item %d has an empty span", item)
			}
			owner, ok := parts[span.PartKey]
			if !ok {
				return fmt.Errorf("acceptance item %d names unknown part %q", item, span.PartKey)
			}
			if !owner.containsOutcome(quote) {
				return fmt.Errorf("part %q does not contain its span of acceptance item %d", span.PartKey, item)
			}
			for _, key := range keys {
				if key != span.PartKey && parts[key].containsOutcome(quote) {
					return fmt.Errorf("parts %q and %q both contain a span of acceptance item %d", span.PartKey, key, item)
				}
			}
			if leadInOwner != "" && (leadIn || len(quotes) == 0) && leadInOwner != span.PartKey {
				return fmt.Errorf("the lead-in and first list outcome must have the same owner at acceptance item %d", item)
			}
			if leadIn {
				leadInOwner = span.PartKey
			} else if substantive(quote) {
				outcomes[span.PartKey] = true
			}
			quotes = append(quotes, quote)
		}
		if strings.Join(quotes, " ") != criterion.text {
			return fmt.Errorf("spans must reconstruct acceptance item %d exactly in source order", item)
		}
		if !leadIn {
			leadInOwner = ""
		}
	}
	if len(spans) > 0 {
		return fmt.Errorf("unexpected or out-of-order acceptance item %d", spans[0].Item)
	}
	for _, key := range keys {
		if !outcomes[key] {
			return fmt.Errorf("part %q must own an acceptance outcome", key)
		}
	}
	return nil
}

func validateReplacementRequirements(source string, parts []ReplacementPart, requirements []ReplacementRequirement) error {
	bodies := make(map[string]string, len(parts))
	for _, part := range parts {
		bodies[part.Key] = part.Body
	}
	for _, req := range requirements {
		quote := criterionText(req.Quote)
		if !substantive(quote) || !containsRequirement(source, quote) {
			return fmt.Errorf("requirement %q must quote the source verbatim", req.Quote)
		}
		if len(req.PartKeys) == 0 {
			return fmt.Errorf("requirement %q needs a destination", quote)
		}
		seen := make(map[string]bool, len(req.PartKeys))
		for _, key := range req.PartKeys {
			if seen[key] || !containsRequirement(bodies[key], quote) {
				return fmt.Errorf("requirement %q needs a distinct destination containing its quote, got %q", quote, key)
			}
			seen[key] = true
		}
	}
	return nil
}

// containsRequirement checks prose throughout a body, allowing wrapping
// within a paragraph or list item and excluding fenced examples.
func containsRequirement(body, quote string) bool {
	var paragraph strings.Builder
	for line := range issueLines(body) {
		if line.fenced || line.trimmed == "" || issueListItem.MatchString(line.trimmed) {
			if strings.Contains(criterionText(paragraph.String()), quote) {
				return true
			}
			paragraph.Reset()
		}
		if !line.fenced {
			paragraph.WriteString(line.raw)
		}
	}
	return strings.Contains(criterionText(paragraph.String()), quote)
}

func substantive(text string) bool {
	return strings.ContainsFunc(criterionText(text), unicode.IsLetter)
}

func validateReplacementRegressions(current []ScopeFinding, parts map[string]issueSection, cases []ReplacementRegression) error {
	blockers := make(map[string]bool)
	for _, finding := range current {
		if finding.Disposition == review.Block {
			if finding.ID == "" || blockers[finding.ID] {
				return fmt.Errorf("missing or repeated current blocker identifier %q", finding.ID)
			}
			blockers[finding.ID] = true
		}
	}
	for _, regression := range cases {
		if !blockers[regression.FindingID] {
			return fmt.Errorf("finding %q is not an unassigned current checked blocker", regression.FindingID)
		}
		if _, ok := parts[regression.PartKey]; !ok || !substantive(regression.Case) {
			return fmt.Errorf("blocker %q needs an owning part and a regression case", regression.FindingID)
		}
		delete(blockers, regression.FindingID)
	}
	for _, finding := range current {
		if blockers[finding.ID] {
			return fmt.Errorf("blocker %q is missing a regression case", finding.ID)
		}
	}
	return nil
}

type FindingProvenance int

const (
	ProvenanceUnknown FindingProvenance = iota
	FindingNew
	FindingCarried
)

// ScopeFinding describes a finding by its checked identity and final
// disposition after any later-round cap. Refuted findings have no disposition.
type ScopeFinding struct {
	ID          string
	Disposition review.Disposition
	Provenance  FindingProvenance
}

// ScopeObservations describes the current diff and attributed ledger charges
// since release or reset. Nil observations are unavailable.
type ScopeObservations struct {
	Files         *int
	ChangedLines  *int // Additions plus deletions.
	ReviewCharges *float64
	TotalCharges  *float64
}

// AssessScopeEarly applies the early-assessment thresholds to already counted
// rejections, oldest first. The caller supplies rounds for the current plan
// cycle and checks the separate allowances for granting a diagnosis.
func AssessScopeEarly(observed ScopeObservations, rejections [][]ScopeFinding) bool {
	if len(rejections) < 2 {
		return false
	}
	for _, round := range rejections[len(rejections)-2:] {
		if !slices.ContainsFunc(round, func(finding ScopeFinding) bool {
			return finding.Disposition == review.Block && finding.Provenance == FindingNew
		}) {
			return false
		}
	}
	return observed.Files != nil && *observed.Files >= 20 ||
		observed.ChangedLines != nil && *observed.ChangedLines >= 1000 ||
		halfReviewSpend(observed.ReviewCharges, observed.TotalCharges)
}

func halfReviewSpend(reviewCharges, totalCharges *float64) bool {
	if reviewCharges == nil || totalCharges == nil {
		return false
	}
	paid, total := *reviewCharges, *totalCharges
	return total > 0 && !math.IsInf(total, 0) && paid >= 0 && paid <= total && paid >= total-paid
}
