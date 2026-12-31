package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

type draftText struct {
	issues.Text
	Workflow *roles.OperatorWorkflow `json:"workflow,omitempty"`
}

func (d draftText) filingDraft(key, kind string) (filing.Draft, error) {
	title, err := field.NewLine(d.Title, field.LineCap)
	if err != nil {
		return filing.Draft{}, fmt.Errorf("draft %q title: %w", key, err)
	}
	body, err := field.NewProse(d.Body, field.ProseCap)
	if err != nil {
		return filing.Draft{}, fmt.Errorf("draft %q body: %w", key, err)
	}
	return filing.Draft{Key: key, Kind: kind, Title: title, Body: body, Workflow: d.Workflow}, nil
}

type keyedDraft struct {
	draftText
	Key  string `json:"key"`
	Kind string `json:"kind"`
}

type designerDraft struct {
	keyedDraft
	Areas       []string `json:"areas"`
	Parent      int      `json:"parent"`
	ParentDraft string   `json:"parent_draft"`
	After       []string `json:"after"`
	BlockedBy   []int    `json:"blocked_by"`
	Blocks      []int    `json:"blocks"`
}

type designerDrafts []designerDraft

// readDesignerDrafts reads the complete draft list from the selected result.
// An omitted key or a null workflow in a replacement drops the earlier value.
func readDesignerDrafts(role string, raw json.RawMessage, c roles.Context) (designerDrafts, error) {
	template, err := roles.Load(role)
	if err != nil {
		return nil, err
	}
	if err := template.ValidateStoredUnder(raw, c); err != nil {
		return nil, err
	}
	var result struct {
		Drafts designerDrafts `json:"drafts"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if _, err := result.Drafts.preview(); err != nil {
		return nil, err
	}
	return result.Drafts, nil
}

func (r reconciler) fileDesignerDrafts(ctx context.Context, source int, drafts designerDrafts) (filing.Result, time.Duration, error) {
	batch := filing.Batch{Source: source, Home: source}
	for _, draft := range drafts {
		input, err := draft.filingDraft(draft.Key, draft.Kind)
		if err != nil {
			return filing.Result{}, 0, err
		}
		input.Areas = draft.Areas
		input.Parent, input.ParentDraft = draft.Parent, draft.ParentDraft
		input.After, input.BlockedBy, input.Blocks = draft.After, draft.BlockedBy, draft.Blocks
		input.NoPlan = draft.Kind == "task"
		batch.Drafts = append(batch.Drafts, input)
	}
	return r.filer.File(ctx, batch)
}

// preview renders the checked drafts in result order. The draft key names the
// same workflow both here and in the filing inputs.
func (drafts designerDrafts) preview() (string, error) {
	var text strings.Builder
	for _, draft := range drafts {
		input, err := draft.filingDraft(draft.Key, draft.Kind)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&text, "### %s (%s)\n\n%s\n\n", field.CodeSpan(input.Key), input.Kind, input.Title.Markdown())
		if input.Workflow != nil {
			text.WriteString(input.Workflow.Markdown())
		}
		fmt.Fprintf(&text, "%s\n\n", input.Body.Markdown())
	}
	if utf8.RuneCountInString(text.String()) > github.TextLimit {
		return "", invalidStop("drafts", "draft preview exceeds the GitHub comment limit")
	}
	return text.String(), nil
}
