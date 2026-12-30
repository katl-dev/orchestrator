package spread

import (
	"cmp"
	"math/big"
	"slices"
	"strconv"
)

// Level is a count, or an exact share when Denominator is positive. A
// nonzero Percent multiplies that value by Percent/100, allowing a revisit
// level to retain its exact share even with very large configured factors.
type Level struct {
	Count, Denominator int
	Percent            int
}

func (s Signal) Level() Level {
	if s.Key.Measure == Hot || s.Key.Measure == UnitShare {
		return Level{Count: s.Count, Denominator: s.Denominator}
	}
	return Level{Count: s.Count}
}

func (l Level) ratio() *big.Rat {
	r := big.NewRat(int64(l.Count), int64(max(1, l.Denominator)))
	if l.Percent != 0 {
		r.Mul(r, big.NewRat(int64(l.Percent), 100))
	}
	return r
}

// RevisitLevel retains the exact share for a hot path and rounds counts up.
// Qualification against the current floor is checked separately at selection.
func RevisitLevel(level Level, percent int) Level {
	if level.Denominator != 0 {
		level.Percent = percent
		return level
	}
	count := big.NewInt(int64(level.Count))
	count.Mul(count, big.NewInt(int64(percent)))
	count.Add(count, big.NewInt(99))
	count.Quo(count, big.NewInt(100))
	if count.IsInt64() && int64(int(count.Int64())) == count.Int64() {
		return Level{Count: int(count.Int64())}
	}
	// No observed count can reach this value. Preserve its product without
	// overflowing the stored integer; comparing an integral observation
	// with the exact product also implements rounding up.
	level.Percent = percent
	return level
}

// Disposition holds selection state across evaluations. EligibleSince is the
// first eligible sequence number, including for keys deferred by the cap.
// RetryAfter is the earliest sequence with enough fresh history after failure.
type Disposition struct {
	Judged        Level
	Next          Level
	EligibleSince int
	RetryAfter    int
	Issue         int
	Reason        string
}

func (d *Disposition) Judge(level Level, settings Settings, reason string) {
	d.Judged, d.Next = level, RevisitLevel(level, settings.RevisitPercent)
	d.EligibleSince, d.RetryAfter, d.Issue = 0, 0, 0
	d.Reason = reason
}

func (d *Disposition) Fail(level Level, sequence int, settings Settings, reason string) {
	d.Judge(level, settings, reason)
	d.Next = level
	d.RetryAfter = sequence + settings.Window
}

// SelectCrossings updates overflow ages and picks at most five uncovered
// qualifying keys. Sequence is a positive first-parent step counter. A
// pending selection must be settled before calling this for a later end.
//
// Unit keys go first. Far more files than units qualify, so in one order a
// package that has lost its scope would not be judged for many windows. A judged
// unit leaves the queue until its revisit level, so units cannot hold every
// review.
func SelectCrossings(signals []Signal, dispositions map[Key]Disposition, open func(int) bool, sequence int) (selected []Signal, deferred int) {
	eligible := map[Key]bool{}
	for _, s := range signals {
		d := dispositions[s.Key]
		if d.Issue != 0 && open(d.Issue) || !s.Qualifies() || sequence < d.RetryAfter ||
			s.Level().ratio().Cmp(d.Next.ratio()) < 0 {
			continue
		}
		eligible[s.Key] = true
		if d.EligibleSince == 0 {
			d.EligibleSince = sequence
			dispositions[s.Key] = d
		}
		selected = append(selected, s)
	}
	for key, d := range dispositions {
		if !eligible[key] && d.EligibleSince != 0 {
			d.EligibleSince = 0
			dispositions[key] = d
		}
	}
	slices.SortFunc(selected, func(a, b Signal) int {
		if a.Key.Unit != b.Key.Unit {
			if a.Key.Unit {
				return -1
			}
			return 1
		}
		if age := cmp.Compare(dispositions[a.Key].EligibleSince, dispositions[b.Key].EligibleSince); age != 0 {
			return age
		}
		return cmp.Or(multiple(b).Cmp(multiple(a)), compareKeys(a.Key, b.Key))
	})
	deferred = max(0, len(selected)-maxCandidates)
	return selected[:min(len(selected), maxCandidates)], deferred
}

func multiple(s Signal) *big.Rat {
	if s.Key.Measure == Hot || s.Key.Measure == UnitShare {
		return big.NewRat(int64(s.Count)*100, int64(s.Denominator)*int64(s.Threshold))
	}
	floor := s.Threshold
	if s.Key.Measure == Together || s.Key.Measure == CoupledUnits {
		floor = s.CountThreshold
	}
	return big.NewRat(int64(s.Count), int64(floor))
}

func compareKeys(a, b Key) int {
	return cmp.Or(cmp.Compare(a.Measure, b.Measure), cmp.Compare(a.Class, b.Class), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Companion, b.Companion),
		cmp.Compare(a.PathHistory, b.PathHistory), cmp.Compare(a.CompanionHistory, b.CompanionHistory),
		cmp.Compare(a.Members, b.Members), cmp.Compare(strconv.FormatBool(a.Unit), strconv.FormatBool(b.Unit)))
}
