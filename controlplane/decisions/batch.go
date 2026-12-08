package decisions

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
)

const batchPrefix = "batch/"

// Batch is the brief data for one read-only ask attempt.
type Batch struct {
	ID      string
	Kind    string
	Context string
	Items   []BatchItem
}

type BatchItem struct {
	Key      string
	Position int
	Question Question
}

type batchRecord struct {
	Kind    string        `json:"kind"`
	Context string        `json:"context"`
	Members []batchMember `json:"members"`
	Result  []byte        `json:"result,omitempty"`
}

type batchMember struct {
	Key      string `json:"key"`
	Round    int    `json:"round"`
	Position int    `json:"position"`
}

type claim struct {
	key   string
	round int
}

type waitingDecision struct {
	key    string
	record decisionRecord
}

func (d *Decisions) wait(ctx context.Context, key controlplane.Key, row controlplane.Resource, record *decisionRecord, now time.Time) (time.Duration, error) {
	keys, err := d.store.List(ctx, controlplane.Decision)
	if err != nil {
		return 0, err
	}
	claimed := make(map[claim]string)
	for _, candidate := range keys {
		if !strings.HasPrefix(candidate.ID, batchPrefix) {
			continue
		}
		var batch batchRecord
		if _, err := d.load(ctx, candidate, &batch); err != nil {
			return 0, err
		}
		for _, member := range batch.Members {
			claimed[claim{key: member.Key, round: member.Round}] = candidate.ID
		}
	}
	if id := claimed[claim{key: key.ID, round: record.Round}]; id != "" {
		record.BatchID = id
		return nextPass, d.write(ctx, key, row, "sent", "batch "+id, "", record)
	}
	if record.Alone || record.Question.Urgent {
		return nextPass, d.seal(ctx, []waitingDecision{{key: key.ID, record: *record}})
	}

	var waiting []waitingDecision
	for _, candidate := range keys {
		if strings.HasPrefix(candidate.ID, batchPrefix) {
			continue
		}
		var other decisionRecord
		otherRow, err := d.load(ctx, candidate, &other)
		if err != nil {
			return 0, err
		}
		q := other.Question
		if otherRow.Phase != "waiting" || other.Alone || q.Urgent ||
			q.Kind != record.Question.Kind || q.Context != record.Question.Context ||
			!now.Before(other.AskedAt.Add(q.Deadline)) || claimed[claim{key: candidate.ID, round: other.Round}] != "" {
			continue
		}
		waiting = append(waiting, waitingDecision{key: candidate.ID, record: other})
	}
	if len(waiting) == 0 {
		return nextPass, nil
	}
	slices.SortFunc(waiting, func(a, b waitingDecision) int {
		if byTime := a.record.AskedAt.Compare(b.record.AskedAt); byTime != 0 {
			return byTime
		}
		return cmp.Compare(a.key, b.key)
	})
	remaining := waiting[0].record.AskedAt.Add(d.cfg.Window).Sub(now)
	if len(waiting) < d.cfg.MaxBatch && remaining > 0 {
		return remaining, nil
	}
	return nextPass, d.seal(ctx, waiting[:min(len(waiting), d.cfg.MaxBatch)])
}

func (d *Decisions) seal(ctx context.Context, waiting []waitingDecision) error {
	leader := waiting[0]
	key := controlplane.Key{Kind: controlplane.Decision, ID: fmt.Sprintf("%s%s#%d", batchPrefix, leader.key, leader.record.Round)}
	batch := batchRecord{Kind: leader.record.Question.Kind, Context: leader.record.Question.Context}
	for i, item := range waiting {
		batch.Members = append(batch.Members, batchMember{Key: item.key, Round: item.record.Round, Position: i + 1})
	}

	// One revision-zero write claims all members. A competing seal of this
	// batch conflicts, and the next pass reads the committed membership.
	return d.write(ctx, key, controlplane.Resource{}, "sealed", "batch sealed", "", &batch)
}

func (d *Decisions) stepBatch(ctx context.Context, key controlplane.Key, row controlplane.Resource, record *decisionRecord, remaining time.Duration) (time.Duration, error) {
	batchKey := controlplane.Key{Kind: controlplane.Decision, ID: record.BatchID}
	var batch batchRecord
	batchRow, err := d.load(ctx, batchKey, &batch)
	if err != nil {
		return 0, err
	}
	switch batchRow.Phase {
	case "sealed":
		return nextPass, d.dispatch(ctx, batchKey, batchRow, &batch)
	case "dispatched":
		result, ended, err := d.asker.Result(ctx, batchKey.ID)
		if err != nil {
			return 0, err
		}
		if !ended {
			return min(remaining, time.Minute), nil
		}
		batch.Result = result
		return nextPass, d.write(ctx, batchKey, batchRow, "returned", "attempt ended", "", &batch)
	case "returned":
		return nextPass, d.judge(ctx, key, row, record, batch)
	default:
		return 0, fmt.Errorf("batch %q has unexpected phase %q", batchKey.ID, batchRow.Phase)
	}
}

func (d *Decisions) dispatch(ctx context.Context, key controlplane.Key, row controlplane.Resource, batch *batchRecord) error {
	brief := Batch{ID: key.ID, Kind: batch.Kind, Context: batch.Context}
	for _, member := range batch.Members {
		var record decisionRecord
		memberKey := controlplane.Key{Kind: controlplane.Decision, ID: member.Key}
		memberRow, err := d.load(ctx, memberKey, &record)
		if err != nil {
			return err
		}
		if memberRow.Revision == 0 {
			return fmt.Errorf("batch %q member %q is missing", key.ID, member.Key)
		}
		brief.Items = append(brief.Items, BatchItem{Key: member.Key, Position: member.Position, Question: record.Question})
	}

	// The Asker deduplicates by the sealed batch ID if a send succeeds
	// before the dispatch checkpoint can be committed.
	if err := d.asker.Send(ctx, brief); err != nil {
		return err
	}
	return d.write(ctx, key, row, "dispatched", "dispatched", "dispatch", batch)
}

type batchResult struct {
	Answers []itemAnswer `json:"answers"`
}

type itemAnswer struct {
	Item   int    `json:"item"`
	Answer string `json:"answer"`
	Reason string `json:"reason"`
}

func (d *Decisions) judge(ctx context.Context, key controlplane.Key, row controlplane.Resource, record *decisionRecord, batch batchRecord) error {
	for _, member := range batch.Members {
		if member.Key != key.ID || member.Round != record.Round {
			continue
		}
		if answer, ok := usableAnswer(batch.Result, member.Position, record.Question); ok {
			record.Answer = answer.Answer
			record.Reason = answer.Reason
			record.AnsweredBy = record.BatchID
			return d.write(ctx, key, row, "answering", "answer "+record.BatchID, "", record)
		}
		if len(batch.Members) == 1 {
			return d.takeDefault(ctx, key, row, record, "unusable")
		}
		record.Round++
		record.Alone = true
		record.BatchID = ""
		return d.write(ctx, key, row, "waiting", "unusable, re-asked alone", "", record)
	}
	return fmt.Errorf("decision %q round %d is missing from batch %q", key.ID, record.Round, record.BatchID)
}

func usableAnswer(raw []byte, position int, q Question) (itemAnswer, bool) {
	var result batchResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return itemAnswer{}, false
	}
	var answer itemAnswer
	matches := 0
	for _, item := range result.Answers {
		if item.Item == position {
			answer = item
			matches++
		}
	}
	allowed := slices.Contains(q.Options, answer.Answer) || (answer.Answer == "maintainer" && q.Escalation != "")
	return answer, matches == 1 && allowed && validLine(answer.Reason)
}

// validLine enforces the Line field in docs/design/delivery.md#what-a-result-may-cause.
func validLine(line string) bool {
	return strings.TrimSpace(line) != "" && utf8.RuneCountInString(line) <= 120 &&
		strings.IndexFunc(line, func(r rune) bool {
			return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
		}) < 0
}
