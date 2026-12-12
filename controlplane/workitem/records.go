package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/review"
)

type Plan struct {
	Generation int64  `json:"generation"`
	Head       string `json:"head"`
}

type Review struct {
	Generation int64          `json:"generation"`
	Head       string         `json:"head"`
	Verdict    review.Verdict `json:"verdict"`
}

type itemRecord struct {
	Issue          int    `json:"issue"`
	Plans          []Plan `json:"plans,omitempty"`
	NextRole       string `json:"next_role,omitempty"`
	ClosedObserved bool   `json:"closed_observed,omitempty"`
}

type reviewRecord struct {
	WorkItem string `json:"work_item"`
	Review
}

// Branch names the WorkItem's pull request branch.
func Branch(n int) string { return fmt.Sprintf("seter/issue-%d", n) }

// RecordPlan records one plan per Planner generation.
func RecordPlan(ctx context.Context, store *controlplane.Store, issue int, generation int64, head string) error {
	key := controlplane.IssueKey(issue)
	row, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return fmt.Errorf("read WorkItem #%d for plan: %w", issue, err)
	}
	item.Plans = append(item.Plans, Plan{Generation: generation, Head: head})
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	// The generation's step fences replay even when a newer plan exists.
	_, err = store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision, Phase: row.Phase, Data: data,
		Step: fmt.Sprintf("plan:%d", generation),
	})
	return err
}

// RecordReview records one Review per reviewer generation and wakes its item.
func RecordReview(ctx context.Context, store *controlplane.Store, issue int, generation int64, head string, verdict review.Verdict) error {
	item := controlplane.IssueKey(issue)
	key := controlplane.Key{Kind: controlplane.Review, ID: fmt.Sprintf("%s/%d", item.ID, generation)}
	data, err := json.Marshal(reviewRecord{
		WorkItem: item.ID, Review: Review{Generation: generation, Head: head, Verdict: verdict},
	})
	if err != nil {
		return err
	}
	// The item and generation key and its checkpoint identify a repeated review.
	written, err := store.Write(ctx, key, controlplane.Change{
		Step: "record", Phase: string(verdict), Data: data, Cause: "review recorded",
	})
	if written {
		store.Requeue(item)
	}
	return err
}

func itemReviews(ctx context.Context, store *controlplane.Store, item controlplane.Key) ([]Review, error) {
	keys, err := store.List(ctx, controlplane.Review)
	if err != nil {
		return nil, err
	}
	var reviews []Review
	for _, key := range keys {
		if !strings.HasPrefix(key.ID, item.ID+"/") {
			continue
		}
		row, err := store.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		var record reviewRecord
		if err := json.Unmarshal(row.Data, &record); err != nil {
			return nil, fmt.Errorf("decode Review %s: %w", key.ID, err)
		}
		reviews = append(reviews, record.Review)
	}
	return reviews, nil
}
