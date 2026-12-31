package filing

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

// WorkflowDraft identifies the filing that supplied a workflow. An original
// draft may have no workflow of its own.
type WorkflowDraft struct {
	Source   int
	Key      string
	Workflow *roles.OperatorWorkflow
	Origin   *IssueOrigin
}

// IssueWorkflows separates the created draft from suggestions that matched it.
type IssueWorkflows struct {
	Original  *WorkflowDraft
	Proposals []WorkflowDraft
}

// Workflows returns the original draft and separately filed workflow proposals
// for an observed standing issue number. If creation is still pending, it
// reconciles the App origin against the saved intent before returning the
// original. It never posts an issue or comment.
func (f *Filer) Workflows(ctx context.Context, number int) (IssueWorkflows, error) {
	keys, err := f.store.FilingKeys(ctx, number)
	if err != nil {
		return IssueWorkflows{}, err
	}
	var result IssueWorkflows
	type origin struct {
		pass *pass
		key  string
	}
	pending := make(map[string]origin)
	for _, key := range keys {
		row, err := f.store.Get(ctx, key)
		if err != nil {
			return IssueWorkflows{}, err
		}
		if row.Revision == 0 {
			continue
		}
		source, err := batchSource(key.ID)
		if err != nil {
			return IssueWorkflows{}, fmt.Errorf("read source of filing %q: %w", key.ID, err)
		}
		p := &pass{filer: f, key: key, row: row, now: f.cfg.Now(), batch: Batch{Source: source}}
		if err := json.Unmarshal(row.Data, &p.record); err != nil {
			return IssueWorkflows{}, err
		}
		for draftKey, rec := range p.Drafts {
			// Deliberate duplication: controlplane/store.go indexes this pending predicate in SQL.
			// Share it if pending creation gains another condition.
			if rec.Match == 0 && rec.Standing == 0 && !rec.Create.IntentAt.IsZero() {
				pending[p.markerKey(draftKey)] = origin{pass: p, key: draftKey}
			}
			if rec.Standing != number {
				continue
			}
			draft := WorkflowDraft{Source: source, Key: draftKey, Workflow: rec.Workflow}
			if rec.Match == 0 {
				if inherited := rec.inheritedOrigin(); inherited != nil {
					draft.Origin = &IssueOrigin{Key: p.markerKey(draftKey), FilingOrigin: *inherited}
				}
				result.Original = &draft
			} else if rec.Workflow != nil {
				result.Proposals = append(result.Proposals, draft)
			}
		}
	}
	slices.SortFunc(result.Proposals, func(a, b WorkflowDraft) int {
		return cmp.Or(cmp.Compare(a.Source, b.Source), cmp.Compare(a.Key, b.Key))
	})
	if result.Original != nil || len(pending) == 0 {
		return result, nil
	}
	issue, err := f.cache.Issue(ctx, number)
	if err != nil {
		return IssueWorkflows{}, err
	}
	marker, ok := issues.MarkerKey(issue.Body, issues.ToolPrefix, OriginKind)
	intent, found := pending[marker]
	if !ok || !found {
		return result, nil
	}
	app, err := f.gh.AppAccountID(ctx)
	if err != nil {
		return IssueWorkflows{}, err
	}
	if key, ok := LoopOrigin(issue, app); !ok || key != marker {
		return result, nil
	}
	p := intent.pass
	rec := p.Drafts[intent.key]
	objects, err := f.originIssues(ctx, marker, rec)
	if err != nil {
		return IssueWorkflows{}, err
	}
	if len(objects) == 0 || objects[0].ID > int64(number) {
		// The issue is already visible but the list can lag. Retry the
		// observation before a caller interprets absence as no original draft.
		return IssueWorkflows{}, fmt.Errorf("pending filing %s is not yet visible in App origin lookup", marker)
	}
	if objects[0].ID != int64(number) {
		return result, nil // The original is the earliest App issue for this key.
	}
	// Record the same checkpoint as File would. A concurrent File pass is
	// fenced by the store revision and observes it on retry.
	rec.Create.Checkpoint(p.now, int64(number))
	rec.checkpointStanding()
	if err := p.save(ctx, State(p.row.Phase), ""); err != nil {
		return IssueWorkflows{}, err
	}
	result.Original = &WorkflowDraft{Source: p.batch.Source, Key: intent.key, Workflow: rec.Workflow}
	if rec.Origin != nil {
		result.Original.Origin = &IssueOrigin{Key: marker, FilingOrigin: *rec.Origin}
	}
	return result, nil
}
