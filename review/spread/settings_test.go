package spread

import (
	"strings"
	"testing"
)

// Every floor and bound must apply to the resolved settings, including values
// explicitly set to zero. The defaults and the boundary values remain legal.
func TestSettingsValidation(t *testing.T) {
	defaults := Defaults()
	if err := defaults.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		key    string
		change func(*Settings)
	}{
		{"repeat_files", func(s *Settings) { s.RepeatFiles = 1 }},
		{"window", func(s *Settings) { s.Window = 0 }},
		{"stride", func(s *Settings) { s.Stride = 0 }},
		{"stride", func(s *Settings) { s.Stride = s.Window + 1 }},
		{"total_p90", func(s *Settings) { s.TotalP90 = 0 }},
		{"code_p90", func(s *Settings) { s.CodeP90 = -1 }},
		{"tests_p90", func(s *Settings) { s.TestsP90 = 0 }},
		{"docs_p90", func(s *Settings) { s.DocsP90 = 0 }},
		{"hot_percent", func(s *Settings) { s.HotPercent = 0 }},
		{"hot_percent", func(s *Settings) { s.HotPercent = 101 }},
		{"together_percent", func(s *Settings) { s.TogetherPercent = 101 }},
		{"together_count", func(s *Settings) { s.TogetherCount = 1 }},
		{"together_count", func(s *Settings) { s.TogetherCount = s.Window + 1 }},
		{"pair_files", func(s *Settings) { s.PairFiles = 1 }},
		{"test_count", func(s *Settings) { s.TestCount = 1 }},
		{"test_count", func(s *Settings) { s.TestCount = s.Window + 1 }},
		{"revisit_percent", func(s *Settings) { s.RevisitPercent = 100 }},
		{"decision_files", func(s *Settings) { s.DecisionFiles = 2 }},
		{"decision_files", func(s *Settings) { s.DecisionFiles = 11 }},
		{"gain_count", func(s *Settings) { s.GainCount = 1 }},
		{"gain_count", func(s *Settings) { s.GainCount = s.Window + 1 }},
		{"unit_percent", func(s *Settings) { s.UnitPercent = 0 }},
		{"unit_percent", func(s *Settings) { s.UnitPercent = 101 }},
		{"unit_growth", func(s *Settings) { s.UnitGrowth = 0 }},
		{"group_count", func(s *Settings) { s.GroupCount = 1 }},
		{"group_count", func(s *Settings) { s.GroupCount = s.Window + 1 }},
		{"group_overlap_percent", func(s *Settings) { s.GroupOverlapPercent = 0 }},
		{"group_overlap_percent", func(s *Settings) { s.GroupOverlapPercent = 101 }},
	} {
		t.Run(tt.key, func(t *testing.T) {
			settings := defaults
			tt.change(&settings)
			if err := settings.Validate(); err == nil || !strings.Contains(err.Error(), "spread."+tt.key) {
				t.Fatalf("validation of %+v: %v", settings, err)
			}
		})
	}
	boundary := Settings{
		RepeatFiles:         2,
		Window:              2,
		Stride:              2,
		TotalP90:            1,
		CodeP90:             1,
		TestsP90:            1,
		DocsP90:             1,
		HotPercent:          100,
		TogetherPercent:     100,
		TogetherCount:       2,
		PairFiles:           2,
		TestCount:           2,
		RevisitPercent:      101,
		DecisionFiles:       10,
		GainCount:           2,
		UnitPercent:         100,
		UnitGrowth:          1,
		GroupCount:          2,
		GroupOverlapPercent: 100,
	}
	if err := boundary.Validate(); err != nil {
		t.Fatal(err)
	}
}
