// Package spread measures how changes reach paths and repeated text edits.
package spread

import "fmt"

// Settings holds the shared floors and window sizes for spread measurement.
// Loaders start from Defaults, so an explicitly configured zero is invalid.
type Settings struct {
	RepeatFiles         int `toml:"repeat_files"`
	DecisionFiles       int `toml:"decision_files"`
	GainCount           int `toml:"gain_count"`
	Window              int `toml:"window"`
	Stride              int `toml:"stride"`
	TotalP90            int `toml:"total_p90"`
	CodeP90             int `toml:"code_p90"`
	TestsP90            int `toml:"tests_p90"`
	DocsP90             int `toml:"docs_p90"`
	HotPercent          int `toml:"hot_percent"`
	TogetherPercent     int `toml:"together_percent"`
	TogetherCount       int `toml:"together_count"`
	PairFiles           int `toml:"pair_files"`
	TestCount           int `toml:"test_count"`
	UnitPercent         int `toml:"unit_percent"`
	UnitGrowth          int `toml:"unit_growth"`
	GroupCount          int `toml:"group_count"`
	GroupOverlapPercent int `toml:"group_overlap_percent"`
	RevisitPercent      int `toml:"revisit_percent"`
}

func Defaults() Settings {
	return Settings{
		RepeatFiles:         4,
		DecisionFiles:       3,
		GainCount:           2,
		Window:              300,
		Stride:              50,
		TotalP90:            21,
		CodeP90:             12,
		TestsP90:            8,
		DocsP90:             6,
		HotPercent:          10,
		TogetherPercent:     75,
		TogetherCount:       8,
		PairFiles:           50,
		TestCount:           8,
		UnitPercent:         25,
		UnitGrowth:          8,
		GroupCount:          2,
		GroupOverlapPercent: 10,
		RevisitPercent:      150,
	}
}

func (s Settings) Validate() error {
	for _, field := range []struct {
		name            string
		value, min, max int // zero max means no upper bound
	}{
		{"repeat_files", s.RepeatFiles, 2, 0},
		{"window", s.Window, 2, 0},
		{"stride", s.Stride, 1, s.Window},
		{"total_p90", s.TotalP90, 1, 0},
		{"code_p90", s.CodeP90, 1, 0},
		{"tests_p90", s.TestsP90, 1, 0},
		{"docs_p90", s.DocsP90, 1, 0},
		{"hot_percent", s.HotPercent, 1, 100},
		{"together_percent", s.TogetherPercent, 1, 100},
		{"together_count", s.TogetherCount, 2, s.Window},
		{"pair_files", s.PairFiles, 2, 0},
		{"test_count", s.TestCount, 2, s.Window},
		{"revisit_percent", s.RevisitPercent, 101, 0},
		{"decision_files", s.DecisionFiles, 3, 10},
		{"gain_count", s.GainCount, 2, s.Window},
		{"unit_percent", s.UnitPercent, 1, 100},
		{"unit_growth", s.UnitGrowth, 1, 0},
		{"group_count", s.GroupCount, 2, s.Window},
		{"group_overlap_percent", s.GroupOverlapPercent, 1, 100},
	} {
		if field.value < field.min {
			return fmt.Errorf("spread.%s must be at least %d", field.name, field.min)
		}
		if field.max != 0 && field.value > field.max {
			return fmt.Errorf("spread.%s must be at most %d", field.name, field.max)
		}
	}
	return nil
}
