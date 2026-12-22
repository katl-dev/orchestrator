package workitem

import (
	"context"
	"encoding/json"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

func riskMarked(snapshot github.Issue, prLabels []string, plans []Plan, label string) bool {
	if label != "" {
		for name := range snapshot.Labels {
			if issues.SameLabel(name, label) {
				return true
			}
		}
		for _, name := range prLabels {
			if issues.SameLabel(name, label) {
				return true
			}
		}
	}
	return len(latestPlan(plans).Risk) != 0
}

type reviewHead struct {
	PR         int                `json:"pr"`
	Base       string             `json:"base"`
	PathsRisky bool               `json:"paths_risky"`
	Config     string             `json:"config"`
	Check      github.KeyedCreate `json:"check"`
}

func (head reviewHead) matches(pr int, base, config string) bool {
	return head.PR == pr && head.Base == base && head.Config == config
}

func reviewHeadKey(item controlplane.Key, head string) controlplane.Key {
	return controlplane.Key{Kind: controlplane.Review, ID: item.ID + "@" + head}
}

func loadReviewHead(ctx context.Context, store *controlplane.Store, item controlplane.Key, head string) (reviewHead, controlplane.Resource, error) {
	row, err := store.Get(ctx, reviewHeadKey(item, head))
	var record reviewHead
	if err == nil && row.Revision != 0 {
		err = json.Unmarshal(row.Data, &record)
	}
	return record, row, err
}

func saveReviewHead(ctx context.Context, store *controlplane.Store, item controlplane.Key, head string, row *controlplane.Resource, record reviewHead) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	written, err := store.Write(ctx, reviewHeadKey(item, head), controlplane.Change{
		ExpectedRevision: row.Revision, Data: data,
	})
	if written {
		row.Revision++
		store.Requeue(item)
	}
	return err
}
