package budget

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/measures"
)

var weekStart = time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)

const (
	fable  = "claude-fable-5-2"
	sonnet = "claude-sonnet-5-5"
	astra  = "gpt-6.2-astra"
)

func agentConfig(t *testing.T) *agent.Config {
	t.Helper()
	weekly := agent.Limit{Window: "weekly", Length: 168 * time.Hour, Anchor: weekStart, Target: 90, Paced: true, Dollars: 100}
	scoped := weekly
	scoped.Scope, scoped.Models = "Fable", []string{fable}
	session := agent.Limit{Window: "session", Length: 5 * time.Hour, Anchor: weekStart, Target: 90}
	opus := "claude-opus-5-5"
	cfg := &agent.Config{
		Pools: map[string]agent.Pool{
			"claude": {Harness: "claude", Limits: []agent.Limit{weekly, scoped, session}},
			"codex":  {Harness: "codex", Limits: []agent.Limit{weekly, session}},
		},
		Models: map[string]string{
			"claude/fable": fable, "claude/sonnet": sonnet, "claude/opus": opus, "codex/astra": astra,
		},
		Families: map[string]string{fable: "anthropic", sonnet: "anthropic", opus: "anthropic", astra: "openai"},
		Roles:    make(map[string][]agent.Profile),
	}
	for role, profiles := range map[string][]string{
		"risky-change-reviewer": {"claude/fable/medium", "codex/astra/high"},
		"designer":              {"claude/fable/medium", "claude/opus/high", "codex/astra/high"},
		"implementer":           {"claude/sonnet/medium", "claude/opus/medium", "codex/astra/high"},
	} {
		for _, raw := range profiles {
			profile, err := agent.ParseProfile(raw)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Roles[role] = append(cfg.Roles[role], profile)
		}
	}
	return cfg
}

func TestPaceAcrossAWeek(t *testing.T) {
	// Reject pacing against the target alone, ignoring the margin, or
	// carrying the ended attempts past the reset of either pool.
	cfg := agentConfig(t)
	a, b := cfg.Pools["claude"], cfg.Pools["codex"]
	var claude, codex []measures.Attempt
	codexReadings := make(poolRecord)
	for hour := 1; hour <= 169; hour++ {
		now := weekStart.Add(time.Duration(hour) * time.Hour)
		if hour <= 168 {
			ended := now.Add(-time.Minute)
			if hour%3 == 0 {
				claude = append(claude, pricedAttempt(ended, sonnet, 2, 1000000))
			}
			if hour%6 == 0 {
				codex = append(codex, pricedAttempt(ended, astra, 5, 1000000))
			}
		}
		if hour%4 == 1 && hour < 168 {
			used := float64(hour / 6 * 5)
			codexReadings["weekly|"] = limitRecord{Reading: &readingRecord{
				ObservedAt: now, Used: used, Mark: used, ResetsAt: weekStart.Add(168 * time.Hour),
			}}
		}
		pa, pb := pacePool(now, 5, a, nil, claude), pacePool(now, 5, b, codexReadings, codex)
		liveHours := hour
		if hour >= 168 {
			liveHours = 0
		}
		line := 90 * float64(liveHours) / 168
		for _, check := range []struct {
			name  string
			pace  limitPace
			total float64
		}{
			{"claude", pa.limits[0], float64(liveHours / 3 * 2)},
			{"codex", pb.limits[0], float64(liveHours / 6 * 5)},
		} {
			want := onPace
			if check.total >= 90 {
				want = spent
			} else if check.total-line > 5 {
				want = ahead
			}
			if check.pace.state != want || check.pace.used != check.total {
				t.Fatalf("hour %d %s state = %v and used %.2f, want %v and %.2f",
					hour, check.name, check.pace.state, check.pace.used, want, check.total)
			}
			if hour == 169 && (check.pace.used != 0 || !check.pace.reset.Equal(weekStart.Add(336*time.Hour))) {
				t.Fatalf("%s did not reset: %+v", check.name, check.pace)
			}
		}
		if hour == 24 && (pa.limits[0].state != onPace || pb.limits[0].state != ahead) {
			t.Fatalf("hour 24: 16%% should be on pace and 20%% ahead, got %+v and %+v", pa.limits[0], pb.limits[0])
		}
	}
}

func TestFallbackUsesManualCalibrationInCurrentWindow(t *testing.T) {
	now := weekStart.Add(2 * time.Hour)
	limit := agent.Limit{Window: "weekly", Anchor: weekStart, Length: 168 * time.Hour, Target: 90, Paced: true}
	attempts := []measures.Attempt{
		pricedAttempt(weekStart.Add(-time.Second), sonnet, 99, 1000000),
		pricedAttempt(weekStart, sonnet, 4, 1000000),
		pricedAttempt(now, sonnet, 99, 1000000),
		pricedAttempt(time.Time{}, sonnet, 99, 1000000),
	}
	if got := paceLimit(now, 5, false, limit, limitRecord{Calibration: 2}, attempts); got.used != 8 || got.state != ahead {
		t.Fatalf("manual fallback = %+v, want 8%% and ahead", got)
	}
	if got := paceLimit(now, 5, false, limit, limitRecord{}, attempts); got.state != onPace || !got.uncalibrated {
		t.Fatalf("no calibration = %+v, want on pace and flagged", got)
	}
	if got := paceLimit(now, 5, true, limit, limitRecord{}, attempts); got.state != spent {
		t.Fatalf("off without calibration = %+v, want spent", got)
	}
}

// Price and input are independent so fixtures can describe fractional usage.
func pricedAttempt(ended time.Time, model string, price float64, input int64) measures.Attempt {
	return measures.Attempt{
		Ended: ended, UsageSequence: 1, UsageFinal: true,
		Usage: map[string]agent.Tokens{model: {Input: input}},
		Rates: map[string]agent.Price{model: {Input: price}},
	}
}

func TestSessionAndScopedLimits(t *testing.T) {
	// A busy session does not pace the account. Only the Fable profiles
	// should step down when the Fable allowance is spent.
	cfg := agentConfig(t)
	now := weekStart.Add(time.Hour)
	reset := weekStart.Add(5 * time.Hour)
	pool := cfg.Pools["claude"]
	for _, tc := range []struct {
		used float64
		want paceState
	}{{80, onPace}, {90, spent}} {
		records := poolRecord{
			"session|": {Reading: &readingRecord{ObservedAt: now, Used: tc.used, ResetsAt: reset}},
		}
		if got := pacePool(now, 5, pool, records, nil).forModel(pool, sonnet); got != tc.want {
			t.Fatalf("session at %v%%: %v, want %v", tc.used, got, tc.want)
		}
	}

	records := poolRecord{
		"weekly|Fable": {Reading: &readingRecord{ObservedAt: now, Used: 90, ResetsAt: weekStart.Add(168 * time.Hour)}},
	}
	b := &Budget{agents: cfg, last: snapshot{pools: map[string]poolPace{
		"claude": pacePool(now, 5, pool, records, nil),
		"codex":  pacePool(now, 5, cfg.Pools["codex"], nil, nil),
	}}}
	for role, want := range map[string]string{
		"risky-change-reviewer": "codex/astra/high",
		"designer":              "claude/opus/high",
		"implementer":           "claude/sonnet/medium",
	} {
		assertChoice(t, b, role, 0, nil, want)
	}
	assertChoice(t, b, "implementer", 1, nil, "claude/opus/medium")
	assertChoice(t, b, "implementer", 3, nil, "")
}

func assertChoice(t *testing.T, b *Budget, role string, from int, author *string, want string) {
	t.Helper()
	got, ok := b.Choose(role, from, author)
	if ok != (want != "") || ok && got.String() != want {
		t.Fatalf("Choose(%s, %d) = %s, %v, want %q", role, from, got, ok, want)
	}
}

func TestChoosePaceAndFamily(t *testing.T) {
	cfg := agentConfig(t)
	now := weekStart.Add(24 * time.Hour)
	b := &Budget{agents: cfg, last: snapshot{pools: make(map[string]poolPace)}}
	author := "claude/sonnet/medium"
	reset := weekStart.Add(168 * time.Hour)
	for _, tc := range []struct {
		claude, codex float64
		want          string
	}{
		{16, 16, "codex/astra/high"},    // Prefer the other family on pace.
		{16, 20, "claude/fable/medium"}, // An on-pace same family beats ahead.
		{90, 20, "codex/astra/high"},    // Fall back to an ahead pool.
		{90, 90, ""},                    // Wait if both pools are spent.
	} {
		for name, used := range map[string]float64{"claude": tc.claude, "codex": tc.codex} {
			rows := poolRecord{"weekly|": {Reading: &readingRecord{ObservedAt: now, Used: used, ResetsAt: reset}}}
			b.last.pools[name] = pacePool(now, 5, cfg.Pools[name], rows, nil)
		}
		assertChoice(t, b, "risky-change-reviewer", 0, &author, tc.want)
	}
}

func TestFleetUsesSmallestPoolLead(t *testing.T) {
	for _, tc := range []struct {
		other float64
		want  Level
	}{{3, 0}, {5, 0}, {10, StepLowerConcurrency}, {11, StepCheaperReviews}} {
		pools := map[string]poolPace{"a": {lead: 12}, "b": {lead: tc.other}}
		if got := fleetLevel(pools, 5); got != tc.want {
			t.Fatalf("leads 12 and %v: level %v, want %v", tc.other, got, tc.want)
		}
	}
	if got := fleetLevel(map[string]poolPace{"a": {lead: 16}, "b": {lead: 17}}, 5); got != StepHoldUnplanned {
		t.Fatalf("leads 16 and 17: level %v, want step 4", got)
	}
}

// The read-only mode must use the configured Designer list, including changes
// to that list, while retaining its own template identity.
func TestDesignerSplitProfiles(t *testing.T) {
	cfg := agentConfig(t)
	cfg.Roles["designer"] = cfg.Roles["designer"][1:]
	b := &Budget{agents: cfg}
	assertChoice(t, b, "designer-split", 0, nil, cfg.Roles["designer"][0].String())
	assertChoice(t, b, "designer-split", 1, nil, cfg.Roles["designer"][1].String())
}

// Retaining a previous profile must respect pacing and family independence,
// while keeping an equally eligible independent profile across rounds.
func TestChooseKeepingUsesBestTier(t *testing.T) {
	cfg := agentConfig(t)
	cfg.Models["claude/author"] = "author"
	cfg.Families["author"] = "third"
	now := weekStart.Add(24 * time.Hour)
	reset := weekStart.Add(168 * time.Hour)
	b := &Budget{agents: cfg, last: snapshot{pools: make(map[string]poolPace)}}
	for _, tc := range []struct {
		name, author, previous, want string
		claude, codex                float64
	}{
		{"retain independent", "claude/author/medium", "codex/astra/high", "codex/astra/high", 16, 16},
		{"previous spent", "claude/author/medium", "codex/astra/high", "claude/fable/medium", 16, 90},
		{"previous ahead", "claude/author/medium", "codex/astra/high", "claude/fable/medium", 16, 20},
		{"previous same family", "claude/sonnet/medium", "claude/fable/medium", "codex/astra/high", 16, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, used := range map[string]float64{"claude": tc.claude, "codex": tc.codex} {
				rows := poolRecord{"weekly|": {Reading: &readingRecord{ObservedAt: now, Used: used, ResetsAt: reset}}}
				b.last.pools[name] = pacePool(now, 5, cfg.Pools[name], rows, nil)
			}
			got, ok := b.ChooseKeeping("risky-change-reviewer", &tc.author, tc.previous)
			if !ok || got.String() != tc.want {
				t.Fatalf("ChooseKeeping = %s, %t, want %s", got, ok, tc.want)
			}
		})
	}
}
