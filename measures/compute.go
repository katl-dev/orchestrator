package measures

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

// Class says what became of an attempt.
type Class string

// The classes.
const (
	ClassRunning    Class = "running"
	ClassLost       Class = "lost"
	ClassPending    Class = "pending"
	ClassSuperseded Class = "superseded"
	ClassFailed     Class = "failed"
	ClassStopped    Class = "stopped"
	ClassUseful     Class = "useful"
)

// Charge says what an attempt's share of spend was spent toward.
type Charge string

// The charges.
const (
	ChargeMerged       Charge = "merged"
	ChargeUnattributed Charge = "unattributed"
	ChargeAbandoned    Charge = "abandoned"
	ChargeOpen         Charge = "open"
)

// Reason says why an attempt's spend is inexact.
type Reason string

// The reasons.
const (
	ReasonMissing   Reason = "missing"
	ReasonPartial   Reason = "partial"
	ReasonUnpriced  Reason = "unpriced"
	ReasonRetention Reason = "retention"
)

var reasons = []Reason{ReasonMissing, ReasonPartial, ReasonUnpriced, ReasonRetention}

// Figure names a dollar figure whose inexact attempts are counted.
type Figure string

// The figures.
const (
	FigurePRDollars       Figure = "pr_dollars"
	FigureMergedPRDollars Figure = "merged_pr_dollars"
	FigureSpendDollars    Figure = "spend_dollars"
	FigureChargedDollars  Figure = "charged_dollars"
)

// Window names a trailing interval ending now.
type Window string

// The windows.
const (
	Window7Days  Window = "7d"
	Window28Days Window = "28d"
)

var windows = []struct {
	name   Window
	length time.Duration
}{
	{Window7Days, 7 * 24 * time.Hour},
	{Window28Days, 28 * 24 * time.Hour},
}

// The keys of Figures.
type (
	PRRole struct {
		PR, Issue int
		Role      string
	}
	WindowCharge struct {
		Window Window
		Charge Charge
	}
	WindowRole struct {
		Window Window
		Role   string
	}
	WindowRoleClass struct {
		Window Window
		Role   string
		Class  Class
	}
	WindowRoleKind struct {
		Window Window
		Role   string
		Kind   agent.LoadKind
	}
	WindowRoleProfile struct {
		Window        Window
		Role, Profile string
	}
	WindowRoleProfileClass struct {
		Window        Window
		Role, Profile string
		Class         Class
	}
	// InexactKey has a PR for FigurePRDollars and a Window for the others.
	InexactKey struct {
		Figure Figure
		Window Window
		PR     int
		Reason Reason
	}
)

type RemovalKey struct {
	Window          Window
	Reason, Verdict string
}

type MergeFigure struct {
	Heads, Enqueues int
	ReadySeconds    float64
}

// Figures holds sums only, so that a ratio is divided after any aggregation.
type Figures struct {
	Reviews       ReviewFigures
	MergeHeads    map[Window]MergeFigure
	QueueRemovals map[RemovalKey]int
	// PRDollars holds the PRs merged in the 28-day window. A PR that no attempt
	// is charged to has a zero under an empty role, here and in
	// MergedPRDollars.
	PRDollars            map[PRRole]float64
	MergedPRs            map[Window]int
	MergedPRDollars      map[WindowRole]float64
	SpendDollars         map[WindowRoleClass]float64
	Attempts             map[WindowRoleProfileClass]int
	ChargedDollars       map[WindowCharge]float64
	CacheReadTokens      map[WindowRoleProfile]int64
	CacheWriteTokens     map[WindowRoleProfile]int64
	Compactions          map[WindowRoleProfile]int
	CompactionObserved   map[WindowRoleProfile]int
	StartupDollars       map[WindowRole]float64
	StartupCohortDollars map[WindowRole]float64
	ReloadDollars        map[WindowRoleKind]float64
	ReloadCohortDollars  map[WindowRole]float64
	Inexact              map[InexactKey]int
}

type attempt struct {
	Attempt
	class   Class
	spend   float64
	inexact []Reason
}

// share is the part of an attempt's spend charged to one issue.
type share struct {
	attempt *attempt
	dollars float64
}

// Compute derives the figures at now. It reads no clock and counts no events,
// so computing the same records again gives the same figures.
func Compute(r Records, now time.Time) (Figures, error) {
	attempts, err := collectAttempts(r.Attempts)
	if err != nil {
		return Figures{}, err
	}
	f := Figures{
		Reviews:              computeReviews(r.Reviews, now),
		MergeHeads:           map[Window]MergeFigure{},
		QueueRemovals:        map[RemovalKey]int{},
		PRDollars:            map[PRRole]float64{},
		MergedPRs:            map[Window]int{},
		MergedPRDollars:      map[WindowRole]float64{},
		SpendDollars:         map[WindowRoleClass]float64{},
		Attempts:             map[WindowRoleProfileClass]int{},
		ChargedDollars:       map[WindowCharge]float64{},
		CacheReadTokens:      map[WindowRoleProfile]int64{},
		CacheWriteTokens:     map[WindowRoleProfile]int64{},
		Compactions:          map[WindowRoleProfile]int{},
		CompactionObserved:   map[WindowRoleProfile]int{},
		StartupDollars:       map[WindowRole]float64{},
		StartupCohortDollars: map[WindowRole]float64{},
		ReloadDollars:        map[WindowRoleKind]float64{},
		ReloadCohortDollars:  map[WindowRole]float64{},
		Inexact:              map[InexactKey]int{},
	}

	attributed := attributeShares(attempts, r, func(a *attempt, charge Charge, dollars float64) {
		for _, w := range windows {
			if within(a.Ended, now, w.length) {
				f.ChargedDollars[WindowCharge{w.name, charge}] += dollars
			}
		}
	})

	prs := slices.SortedFunc(slices.Values(r.MergedPRs), func(a, b MergedPR) int { return cmp.Compare(a.Number, b.Number) })
	for _, w := range windows {
		f.addMergedPRs(w.name, w.length, prs, attributed, now)
		f.addEnded(w.name, w.length, attempts, now)
		f.addMergeHeads(w.name, w.length, r.MergeHeads, now)
	}
	return f, nil
}

// MergedShare is the recorded portion of one attempt charged to a PR.
type MergedShare struct {
	AttemptID string
	Dollars   float64
	Inexact   []Reason
}

// MergedShares exposes the dashboard's attribution without a time cutoff.
// Supply the cohort's merges and each issue's preceding merge boundary (or
// its full history). An absent entry means no attempt was attributed to the PR.
func MergedShares(r Records) (map[int][]MergedShare, error) {
	attempts, err := collectAttempts(r.Attempts)
	if err != nil {
		return nil, err
	}
	result := map[int][]MergedShare{}
	for pr, shares := range attributeShares(attempts, r, nil) {
		for _, s := range shares {
			result[pr] = append(result[pr], MergedShare{
				AttemptID: s.attempt.ID,
				Dollars:   s.dollars,
				Inexact:   s.attempt.inexact,
			})
		}
	}
	return result, nil
}

func attributeShares(attempts []*attempt, r Records, visit func(*attempt, Charge, float64)) map[int][]share {
	merges := MergesByIssue(r.MergedPRs)
	attributed := map[int][]share{}
	for _, a := range attempts {
		issues := a.Issues
		if len(issues) == 0 {
			issues = []int{0}
		}
		dollars := a.spend / float64(len(issues))
		for _, issue := range issues {
			charge, pr := chargeOf(issue, a.Granted, merges[issue], r.Closed[issue])
			if charge == ChargeMerged {
				attributed[pr] = append(attributed[pr], share{a, dollars})
			}
			if visit != nil {
				visit(a, charge, dollars)
			}
		}
	}

	return attributed
}

func (f *Figures) addMergeHeads(window Window, length time.Duration, heads []MergeHead, now time.Time) {
	var totals MergeFigure
	for _, head := range heads {
		if within(head.Merged, now, length) {
			totals.Heads++
			totals.Enqueues += head.Enqueues
			if !head.Ready.IsZero() && !head.Ready.After(head.Merged) {
				totals.ReadySeconds += head.Merged.Sub(head.Ready).Seconds()
			}
		}
		for _, removal := range head.Removals {
			if within(removal.At, now, length) {
				f.QueueRemovals[RemovalKey{window, removal.Reason, removal.Verdict}]++
			}
		}
	}
	f.MergeHeads[window] = totals
}

// addMergedPRs adds the figures grouped by when a PR merged.
func (f *Figures) addMergedPRs(window Window, length time.Duration, prs []MergedPR, attributed map[int][]share, now time.Time) {
	summed := map[*attempt]bool{}
	for _, pr := range prs {
		if !within(pr.Merged, now, length) {
			continue
		}
		f.MergedPRs[window]++
		if len(attributed[pr.Number]) == 0 {
			f.MergedPRDollars[WindowRole{Window: window}] += 0
			if window == Window28Days {
				f.PRDollars[PRRole{PR: pr.Number, Issue: pr.Issue}] = 0
			}
		}
		own := map[*attempt]bool{}
		for _, s := range attributed[pr.Number] {
			role, dollars := s.attempt.Role, s.dollars
			f.MergedPRDollars[WindowRole{window, role}] += dollars
			// The per-PR figure is published once, over the longest window.
			if window == Window28Days {
				f.PRDollars[PRRole{pr.Number, pr.Issue, role}] += dollars
			}
			own[s.attempt], summed[s.attempt] = true, true
		}
		if window == Window28Days {
			f.addInexact(InexactKey{Figure: FigurePRDollars, PR: pr.Number}, own)
		}
	}
	f.addInexact(InexactKey{Figure: FigureMergedPRDollars, Window: window}, summed)
}

// addEnded adds the figures grouped by when an attempt ended.
func (f *Figures) addEnded(window Window, length time.Duration, attempts []*attempt, now time.Time) {
	ended := map[*attempt]bool{}
	for _, a := range attempts {
		if a.class == ClassRunning || !within(a.Ended, now, length) {
			continue
		}
		ended[a] = true
		role := WindowRole{window, a.Role}
		profile := WindowRoleProfile{window, a.Role, a.Profile}
		f.SpendDollars[WindowRoleClass{window, a.Role, a.class}] += a.spend
		f.Attempts[WindowRoleProfileClass{window, a.Role, a.Profile, a.class}]++

		// Adding zero keeps a series for a group that nothing was measured in,
		// so its coverage reads as none and not as absent.
		var read, written int64
		for _, t := range a.Usage {
			read += t.CacheRead
			written += t.TotalWrites()
		}
		f.CacheReadTokens[profile] += read
		f.CacheWriteTokens[profile] += written

		compactions := a.CompactionsObserved
		f.Compactions[profile] += 0
		f.CompactionObserved[profile] += 0
		if compactions {
			f.Compactions[profile] += a.Compactions
			f.CompactionObserved[profile]++
		}

		f.StartupDollars[role] += 0
		f.StartupCohortDollars[role] += 0
		f.ReloadCohortDollars[role] += 0
		f.ReloadDollars[WindowRoleKind{window, role.Role, agent.LoadResume}] += 0
		f.ReloadDollars[WindowRoleKind{window, role.Role, agent.LoadCompaction}] += 0
		if !a.LoadsObserved || len(a.inexact) > 0 {
			continue
		}
		f.StartupDollars[role] += loadDollars(a.Loads[agent.LoadStart], a.Rates)
		f.StartupCohortDollars[role] += a.spend
		if !compactions {
			continue
		}
		for _, kind := range []agent.LoadKind{agent.LoadResume, agent.LoadCompaction} {
			f.ReloadDollars[WindowRoleKind{window, role.Role, kind}] += loadDollars(a.Loads[kind], a.Rates)
		}
		f.ReloadCohortDollars[role] += a.spend
	}
	f.addInexact(InexactKey{Figure: FigureSpendDollars, Window: window}, ended)
	// Spend by charge sums the shares of the same attempts.
	f.addInexact(InexactKey{Figure: FigureChargedDollars, Window: window}, ended)
}

// addInexact counts the inexact attempts among those a figure summed, with an
// explicit zero for each reason none of them has.
func (f *Figures) addInexact(key InexactKey, summed map[*attempt]bool) {
	for _, reason := range reasons {
		key.Reason = reason
		count := 0
		for a := range summed {
			if slices.Contains(a.inexact, reason) {
				count++
			}
		}
		f.Inexact[key] = count
	}
}

// collectAttempts orders attempts by ID so floating-point sums repeat exactly.
func collectAttempts(records []Attempt) ([]*attempt, error) {
	ordered := slices.SortedFunc(slices.Values(records), func(a, b Attempt) int { return cmp.Compare(a.ID, b.ID) })
	attempts := make([]*attempt, 0, len(ordered))
	for i, record := range ordered {
		if i > 0 && record.ID == ordered[i-1].ID {
			return nil, fmt.Errorf("duplicate attempt ID %q", record.ID)
		}
		if err := validate(record); err != nil {
			return nil, fmt.Errorf("attempt %q: %w", record.ID, err)
		}
		a := &attempt{Attempt: record, class: classOf(record)}
		a.spend, a.inexact = spendOf(record)
		attempts = append(attempts, a)
	}
	return attempts, nil
}

func validate(a Attempt) error {
	seen := make(map[int]bool, len(a.Issues))
	for _, issue := range a.Issues {
		if seen[issue] {
			return fmt.Errorf("repeated issue %d", issue)
		}
		seen[issue] = true
	}
	switch a.State {
	case StateOpen, StateExpired, StateEnded, StateSettled:
	default:
		return fmt.Errorf("unknown state %q", a.State)
	}
	switch a.Settlement {
	case SettlementApplied, SettlementFenced:
	case "":
		if a.State == StateSettled {
			return fmt.Errorf("settled without a settlement")
		}
	default:
		return fmt.Errorf("unknown settlement %q", a.Settlement)
	}
	if a.Outcome == "" {
		if a.Settlement == SettlementApplied {
			return fmt.Errorf("applied without an outcome")
		}
	} else if !a.Outcome.Valid() {
		return fmt.Errorf("unknown outcome %q", a.Outcome)
	}
	return nil
}

func classOf(a Attempt) Class {
	switch {
	case a.State == StateOpen:
		return ClassRunning
	case a.State == StateExpired:
		return ClassLost
	case a.State == StateEnded:
		return ClassPending
	case a.Settlement == SettlementFenced:
		return ClassSuperseded
	case a.Outcome == OutcomeFailed:
		return ClassFailed
	case a.Outcome == OutcomeStopped:
		return ClassStopped
	default:
		return ClassUseful
	}
}

// MergesByIssue groups merged PRs for the budget design's attribution rule.
// Each issue's merges are ordered by merge time, then by PR number.
func MergesByIssue(prs []MergedPR) map[int][]MergedPR {
	merges := map[int][]MergedPR{}
	for _, pr := range prs {
		merges[pr.Issue] = append(merges[pr.Issue], pr)
	}
	for _, prs := range merges {
		slices.SortFunc(prs, func(a, b MergedPR) int {
			if byTime := a.Merged.Compare(b.Merged); byTime != 0 {
				return byTime
			}
			return cmp.Compare(a.Number, b.Number)
		})
	}
	return merges
}

// MergeFor assigns an attempt to the earliest merge strictly after at, as
// required by the budget design. Merges is one issue's list from MergesByIssue.
func MergeFor(at time.Time, merges []MergedPR) (MergedPR, bool) {
	for _, pr := range merges {
		if pr.Merged.After(at) {
			return pr, true
		}
	}
	return MergedPR{}, false
}

// chargeOf returns the charge for an issue's share and its PR number if merged.
// Merges are ordered earliest first.
func chargeOf(issue int, granted time.Time, merges []MergedPR, closed bool) (Charge, int) {
	if issue == 0 {
		return ChargeUnattributed, 0
	}
	if pr, ok := MergeFor(granted, merges); ok {
		return ChargeMerged, pr.Number
	}
	if closed {
		return ChargeAbandoned, 0
	}
	return ChargeOpen, 0
}

func spendOf(a Attempt) (float64, []Reason) {
	return Spend(a, nil)
}

// Spend prices an attempt's usage at its recorded rates. A nil filter counts
// every model. A counted model without a rate is left out and reported.
func Spend(a Attempt, counts func(modelID string) bool) (float64, []Reason) {
	var spend float64
	var unpriced, retention bool
	for _, model := range slices.Sorted(maps.Keys(a.Usage)) {
		if counts != nil && !counts(model) {
			continue
		}
		tokens := a.Usage[model]
		retention = retention || tokens.CacheWriteUnstated > 0
		price, ok := a.Rates[model]
		if !ok {
			unpriced = true
			continue
		}
		spend += price.Cost(tokens)
	}
	var inexact []Reason
	if a.UsageSequence == 0 {
		inexact = append(inexact, ReasonMissing)
	} else if !a.UsageFinal {
		inexact = append(inexact, ReasonPartial)
	}
	if unpriced {
		inexact = append(inexact, ReasonUnpriced)
	}
	if retention {
		inexact = append(inexact, ReasonRetention)
	}
	return spend, inexact
}

// loadDollars prices the input side of load requests; their output is work.
// Only models with a recorded rate contribute.
func loadDollars(loads map[string]agent.Tokens, prices map[string]agent.Price) float64 {
	var dollars float64
	for _, model := range slices.Sorted(maps.Keys(loads)) {
		price, ok := prices[model]
		if !ok {
			continue
		}
		tokens := loads[model]
		tokens.Output = 0
		dollars += price.Cost(tokens)
	}
	return dollars
}

// within reports whether t is in the half-open window [now-length, now).
func within(t, now time.Time, length time.Duration) bool {
	return !t.IsZero() && !t.Before(now.Add(-length)) && t.Before(now)
}
