package workitem

import (
	"context"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
)

// MergeMeasures supplies the exporter with a snapshot of the merge records.
func MergeMeasures(store *controlplane.Store) func(context.Context) ([]measures.MergeHead, error) {
	return func(ctx context.Context) ([]measures.MergeHead, error) {
		keys, err := store.List(ctx, controlplane.Merge)
		if err != nil {
			return nil, err
		}
		var heads []measures.MergeHead
		for _, key := range keys {
			record, _, err := LoadMerge(ctx, store, key)
			if err != nil {
				return nil, err
			}
			for _, past := range record.PastMerges {
				heads = append(heads, measures.MergeHead{
					Number:   past.PR,
					Ready:    past.Ready,
					Merged:   past.Merged,
					Enqueues: past.Enqueues,
				})
			}
			head := measures.MergeHead{
				Number:   record.PR,
				Ready:    record.ReadySince,
				Merged:   record.Merged,
				Enqueues: record.Enqueues,
			}
			for _, removal := range record.Removals {
				head.Removals = append(head.Removals, measures.QueueRemoval{
					At:      removal.Observed,
					Reason:  removal.Reason,
					Verdict: removal.Verdict,
				})
			}
			heads = append(heads, head)
		}
		return heads, nil
	}
}
