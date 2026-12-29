package filing

import (
	"context"

	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/target"
)

// A saved allotment holds its slot even while the create is unconfirmed.
type foundDraft struct {
	ReleaseKey string `json:"release_key"`
	Source     int    `json:"source"`
	Milestone  int    `json:"milestone"`
	OverLimit  bool   `json:"over_limit"`
}

func (rec *draftRecord) overLimit() bool {
	return rec.Found != nil && rec.Found.OverLimit
}

// The caller holds foundMu until it saves the plan, so other sources see
// these allotments before deciding which of their drafts fit.
func (p *pass) allotFoundWork(ctx context.Context, cfg target.Config, pending []Draft, planned map[string]*draftRecord) error {
	current, _, err := release.InWork(ctx, p.filer.store)
	if err != nil || current == nil {
		return err
	}
	count, err := p.filer.store.FoundWork(ctx, current.Key)
	if err != nil {
		return err
	}
	admitRank := cfg.Priority.TopRank() - cfg.Release.AdmitPriority + 1
	for _, draft := range pending {
		rec := planned[draft.Key]
		if rec.Match != 0 {
			continue
		}
		rec.Found = &foundDraft{ReleaseKey: current.Key, Source: p.batch.Source}
		if count.Filed >= cfg.Release.FoundFiled {
			rec.Found.OverLimit = true
			continue
		}
		count.Filed++
		rank := cfg.Priority.Rank(rec.Priority)
		if rank > 0 && rank >= admitRank && count.Joined < cfg.Release.FoundAdmitted {
			rec.Found.Milestone = current.Milestone
			count.Joined++
		}
	}
	return nil
}
