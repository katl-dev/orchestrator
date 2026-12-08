package agent

import "cmp"

// UsageReport folds attempt events into the usage snapshot described in
// docs/design/budget.md. The runner assigns the sequence and finality.
type UsageReport struct {
	Tokens              map[string]Tokens
	Compactions         int
	CompactionsObserved bool
	Loads               map[LoadKind]map[string]Tokens
	LoadsObserved       bool

	modelID string
}

// NewUsageReport sets observation flags from the harness's capabilities and
// uses modelID for events whose stream did not identify the model.
func NewUsageReport(c Capabilities, modelID string) *UsageReport {
	return &UsageReport{
		Tokens:              make(map[string]Tokens),
		CompactionsObserved: c.CompactionEvents,
		Loads:               make(map[LoadKind]map[string]Tokens),
		LoadsObserved:       c.RequestUsage,
		modelID:             modelID,
	}
}

// Add records the latest usage and compaction totals and sums individual loads.
func (r *UsageReport) Add(e Event) {
	switch e.Kind {
	case EventUsage:
		r.Tokens[cmp.Or(e.Usage.ModelID, r.modelID)] = e.Usage.Tokens
	case EventCompaction:
		r.Compactions = e.Compaction.Count
	case EventLoad:
		load := e.Load
		byModel := r.Loads[load.Kind]
		if byModel == nil {
			byModel = make(map[string]Tokens)
			r.Loads[load.Kind] = byModel
		}
		model := cmp.Or(load.ModelID, r.modelID)
		byModel[model] = byModel[model].Add(load.Tokens)
	}
}
