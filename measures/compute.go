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

// Charge says what a line's share of spend was spent toward.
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
		PR, Issue  int
		Lane, Role string
	}
	WindowLane struct {
		Window Window
		Lane   string
	}
	WindowLaneRole struct {
		Window     Window
		Lane, Role string
	}
	WindowLaneCharge struct {
		Window Window
		Lane   string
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
		Kind   LoadKind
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

// Figures holds sums only, so that a ratio is divided after any aggregation.
type Figures struct {
	// PRDollars holds the PRs merged in the 28-day window. A PR that no line
	// is charged to has a zero under an empty role, here and in
	// MergedPRDollars.
	PRDollars            map[PRRole]float64
	MergedPRs            map[WindowLane]int
	MergedPRDollars      map[WindowLaneRole]float64
	SpendDollars         map[WindowRoleClass]float64
	Attempts             map[WindowRoleProfileClass]int
	ChargedDollars       map[WindowLaneCharge]float64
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

// attempt is one attempt's facts, read from its primary line.
type attempt struct {
	primary Line
	lines   []Line
	row     *AttemptRow
	class   Class
	inexact []Reason
}

// share is one line charged to a merged PR.
type share struct {
	attempt *attempt
	line    Line
}

// Compute derives the figures at now. It reads no clock and counts no events,
// so computing the same records again gives the same figures.
func Compute(r Records, now time.Time) (Figures, error) {
	attempts, err := collectAttempts(r)
	if err != nil {
		return Figures{}, err
	}
	f := Figures{
		PRDollars:            map[PRRole]float64{},
		MergedPRs:            map[WindowLane]int{},
		MergedPRDollars:      map[WindowLaneRole]float64{},
		SpendDollars:         map[WindowRoleClass]float64{},
		Attempts:             map[WindowRoleProfileClass]int{},
		ChargedDollars:       map[WindowLaneCharge]float64{},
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

	// Each issue's merges, earliest first.
	merges := map[int][]MergedPR{}
	for _, pr := range r.MergedPRs {
		merges[pr.Issue] = append(merges[pr.Issue], pr)
	}
	for _, prs := range merges {
		slices.SortFunc(prs, func(a, b MergedPR) int { return a.Merged.Compare(b.Merged) })
	}

	attributed := map[int][]share{} // by PR number
	for _, a := range attempts {
		for _, line := range a.lines {
			charge, pr := chargeOf(line, a.primary.Granted, merges[line.Issue], r)
			if charge == ChargeMerged {
				attributed[pr] = append(attributed[pr], share{a, line})
			}
			for _, w := range windows {
				if within(a.primary.Ended, now, w.length) {
					f.ChargedDollars[WindowLaneCharge{w.name, line.Lane, charge}] += a.primary.Spend / float64(line.Shares)
				}
			}
		}
	}

	prs := slices.SortedFunc(slices.Values(r.MergedPRs), func(a, b MergedPR) int { return cmp.Compare(a.Number, b.Number) })
	for _, w := range windows {
		f.addMergedPRs(w.name, w.length, prs, attributed, now)
		f.addEnded(w.name, w.length, attempts, now)
	}
	return f, nil
}

// addMergedPRs adds the figures grouped by when a PR merged.
func (f *Figures) addMergedPRs(window Window, length time.Duration, prs []MergedPR, attributed map[int][]share, now time.Time) {
	summed := map[*attempt]bool{}
	for _, pr := range prs {
		if !within(pr.Merged, now, length) {
			continue
		}
		lane, generation := LaneNone, 0
		for i, s := range attributed[pr.Number] {
			if i == 0 || s.line.Generation > generation {
				lane, generation = s.line.Lane, s.line.Generation
			}
		}
		f.MergedPRs[WindowLane{window, lane}]++
		if len(attributed[pr.Number]) == 0 {
			f.MergedPRDollars[WindowLaneRole{Window: window, Lane: lane}] += 0
			if window == Window28Days {
				f.PRDollars[PRRole{PR: pr.Number, Issue: pr.Issue, Lane: lane}] = 0
			}
		}
		own := map[*attempt]bool{}
		for _, s := range attributed[pr.Number] {
			role, dollars := s.attempt.primary.Role, s.attempt.primary.Spend/float64(s.line.Shares)
			f.MergedPRDollars[WindowLaneRole{window, lane, role}] += dollars
			// The per-PR figure is published once, over the longest window.
			if window == Window28Days {
				f.PRDollars[PRRole{pr.Number, pr.Issue, lane, role}] += dollars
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
		if a.class == ClassRunning || !within(a.primary.Ended, now, length) {
			continue
		}
		ended[a] = true
		role := WindowRole{window, a.primary.Role}
		profile := WindowRoleProfile{window, a.primary.Role, a.primary.Profile}
		f.SpendDollars[WindowRoleClass{window, a.primary.Role, a.class}] += a.primary.Spend
		f.Attempts[WindowRoleProfileClass{window, a.primary.Role, a.primary.Profile, a.class}]++

		// Adding zero keeps a series for a group that nothing was measured in,
		// so its coverage reads as none and not as absent.
		var read, written int64
		for _, t := range a.primary.Usage {
			read += t.CacheRead
			written += t.CacheWriteShort + t.CacheWriteLong + t.CacheWriteUnstated
		}
		f.CacheReadTokens[profile] += read
		f.CacheWriteTokens[profile] += written

		compactions := a.row != nil && a.row.CompactionsObserved
		f.Compactions[profile] += 0
		f.CompactionObserved[profile] += 0
		if compactions {
			f.Compactions[profile] += a.row.Compactions
			f.CompactionObserved[profile]++
		}

		f.StartupDollars[role] += 0
		f.StartupCohortDollars[role] += 0
		f.ReloadCohortDollars[role] += 0
		f.ReloadDollars[WindowRoleKind{window, role.Role, LoadResume}] += 0
		f.ReloadDollars[WindowRoleKind{window, role.Role, LoadCompaction}] += 0
		if a.row == nil || !a.row.LoadsObserved || len(a.inexact) > 0 {
			continue
		}
		startup, ok := loadDollars(a.row.Loads[LoadStart], a.primary.Rates)
		if !ok {
			continue
		}
		f.StartupDollars[role] += startup
		f.StartupCohortDollars[role] += a.primary.Spend
		if !compactions {
			continue
		}
		resume, resumePriced := loadDollars(a.row.Loads[LoadResume], a.primary.Rates)
		compaction, compactionPriced := loadDollars(a.row.Loads[LoadCompaction], a.primary.Rates)
		if resumePriced && compactionPriced {
			f.ReloadDollars[WindowRoleKind{window, role.Role, LoadResume}] += resume
			f.ReloadDollars[WindowRoleKind{window, role.Role, LoadCompaction}] += compaction
			f.ReloadCohortDollars[role] += a.primary.Spend
		}
	}
	f.addInexact(InexactKey{Figure: FigureSpendDollars, Window: window}, ended)
	// Spend by charge sums the lines of the same attempts.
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

// collectAttempts joins lines and rows by attempt ID, in a fixed order so that
// sums of floating-point dollars repeat exactly.
func collectAttempts(r Records) ([]*attempt, error) {
	lines := map[string][]Line{}
	for _, line := range r.Lines {
		if err := validate(line); err != nil {
			return nil, fmt.Errorf("line of attempt %q on issue %d: %w", line.AttemptID, line.Issue, err)
		}
		lines[line.AttemptID] = append(lines[line.AttemptID], line)
	}
	rows := map[string]*AttemptRow{}
	for _, row := range r.Attempts {
		rows[row.AttemptID] = &row
	}
	attempts := make([]*attempt, 0, len(lines))
	for _, id := range slices.Sorted(maps.Keys(lines)) {
		own := lines[id]
		slices.SortFunc(own, func(a, b Line) int { return cmp.Compare(a.Issue, b.Issue) })
		primary := own[0]
		for _, line := range own {
			if line.Issue == line.PrimaryIssue {
				primary = line
			}
		}
		a := &attempt{primary: primary, lines: own, row: rows[id], class: classOf(primary)}
		a.inexact = spendOf(primary)
		attempts = append(attempts, a)
	}
	return attempts, nil
}

func validate(line Line) error {
	if line.Shares < 1 {
		return fmt.Errorf("shared between %d issues", line.Shares)
	}
	switch line.State {
	case StateOpen, StateExpired, StateEnded, StateSettled:
	default:
		return fmt.Errorf("unknown state %q", line.State)
	}
	switch line.Settlement {
	case SettlementApplied, SettlementFenced:
	case "":
		if line.State == StateSettled {
			return fmt.Errorf("settled without a settlement")
		}
	default:
		return fmt.Errorf("unknown settlement %q", line.Settlement)
	}
	switch line.Outcome {
	case OutcomeDone, OutcomeStopped, OutcomeFailed:
	case "":
		if line.Settlement == SettlementApplied {
			return fmt.Errorf("applied without an outcome")
		}
	default:
		return fmt.Errorf("unknown outcome %q", line.Outcome)
	}
	return nil
}

func classOf(line Line) Class {
	switch {
	case line.State == StateOpen:
		return ClassRunning
	case line.State == StateExpired:
		return ClassLost
	case line.State == StateEnded:
		return ClassPending
	case line.Settlement == SettlementFenced:
		return ClassSuperseded
	case line.Outcome == OutcomeFailed:
		return ClassFailed
	case line.Outcome == OutcomeStopped:
		return ClassStopped
	default:
		return ClassUseful
	}
}

// chargeOf takes the attempt's grant time, from its primary line, and the merges
// of the line's issue, earliest first. It returns the PR number when the charge
// is merged.
func chargeOf(line Line, granted time.Time, merges []MergedPR, r Records) (Charge, int) {
	for _, pr := range merges {
		if pr.Merged.After(granted) {
			return ChargeMerged, pr.Number
		}
	}
	switch {
	case r.UnattributedIssue != 0 && line.Issue == r.UnattributedIssue:
		return ChargeUnattributed, 0
	case r.Closed[line.Issue]:
		return ChargeAbandoned, 0
	default:
		return ChargeOpen, 0
	}
}

// spendOf classifies the coverage of a line's recorded spend.
func spendOf(line Line) []Reason {
	var unpriced, retention bool
	for model, tokens := range line.Usage {
		retention = retention || tokens.CacheWriteUnstated > 0
		_, priced := line.Rates[model]
		unpriced = unpriced || !priced && tokens != (agent.Tokens{})
	}
	var inexact []Reason
	if line.UsageSequence == 0 {
		inexact = append(inexact, ReasonMissing)
	} else if !line.UsageFinal {
		inexact = append(inexact, ReasonPartial)
	}
	if unpriced {
		inexact = append(inexact, ReasonUnpriced)
	}
	if retention {
		inexact = append(inexact, ReasonRetention)
	}
	return inexact
}

// loadDollars prices the input side of load requests; their output is work.
// If any input-side tokens lack a recorded rate, the load is unmeasured.
func loadDollars(loads map[string]agent.Tokens, rates map[string]agent.Price) (float64, bool) {
	var dollars float64
	for _, model := range slices.Sorted(maps.Keys(loads)) {
		tokens := loads[model]
		tokens.Output = 0
		if tokens == (agent.Tokens{}) {
			continue
		}
		price, ok := rates[model]
		if !ok {
			return 0, false
		}
		dollars += price.Cost(tokens)
	}
	return dollars, true
}

// within reports whether t is in the half-open window [now-length, now).
func within(t, now time.Time, length time.Duration) bool {
	return !t.IsZero() && !t.Before(now.Add(-length)) && t.Before(now)
}
