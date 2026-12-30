// Package answers reads the parts of a model's answer that several jobs share:
// a need, the follow-ups, cited code and the problems that refuse an answer.
//
// It imports no job, nothing of the loop and never control: only control/jobs and
// packages that import no part of the loop.
package answers

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// KindlingPath marks a follow-up whose change touches kindling/. The
// templates have no field for it, so kindling reads the title and body, and the
// role supplements tell the agent to write the path in this form.
const KindlingPath = "kindling/"

func MentionsKindling(title, body string) bool {
	return strings.Contains(title, KindlingPath) || strings.Contains(body, KindlingPath)
}

// Need mirrors the template's need group. Fields that apply to one kind
// of need are null for the others.
type Need struct {
	Kind      string   `json:"kind"`
	Missing   string   `json:"missing"`
	Blocks    *string  `json:"blocks"`
	Why       *string  `json:"why"`
	Issue     *int     `json:"issue"`
	Commands  []string `json:"commands"`
	Tried     *string  `json:"tried"`
	State     *string  `json:"state"`
	Concluded *string  `json:"concluded"`
	Suggest   *string  `json:"suggest"`
	Category  *string  `json:"category"`
	Scope     *string  `json:"scope"`
	Steps     *string  `json:"steps"`
}

// FollowUp mirrors the template's follow_up group, which names other follow-ups
// by key where a draft names them by position.
type FollowUp struct {
	Key         string                  `json:"key"`
	Title       string                  `json:"title"`
	Body        string                  `json:"body"`
	Kind        string                  `json:"kind"`
	Areas       []string                `json:"areas"`
	Parent      *int                    `json:"parent"`
	ParentDraft *string                 `json:"parent_draft"`
	After       []string                `json:"after"`
	BlockedBy   []int                   `json:"blocked_by"`
	Blocks      []int                   `json:"blocks"`
	Workflow    *roles.OperatorWorkflow `json:"workflow"`
}

func Deref[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}

// Problems lists what the template's validator refuses, one line per
// problem, each led by its path in the result.
func Problems(err error) []string {
	var invalid *roles.Invalid
	if !errors.As(err, &invalid) {
		return []string{"$: " + err.Error()}
	}
	problems := make([]string, 0, len(invalid.Problems))
	for _, p := range invalid.Problems {
		problems = append(problems, p.Path+": "+p.Message)
	}
	return problems
}

// AddRequiredProperty adds one required top-level property to a role's result
// schema for a particular Kindling launch.
func AddRequiredProperty(schema json.RawMessage, name string, property json.RawMessage) (json.RawMessage, error) {
	var object, properties map[string]json.RawMessage
	var required []string
	if err := json.Unmarshal(schema, &object); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(object["properties"], &properties); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(object["required"], &required); err != nil {
		return nil, err
	}
	properties[name] = property
	var err error
	if object["properties"], err = json.Marshal(properties); err != nil {
		return nil, err
	}
	if object["required"], err = json.Marshal(append(required, name)); err != nil {
		return nil, err
	}
	return json.Marshal(object)
}

// SplitProperty reads a Kindling extension if present and strips it before
// validation against the shared template.
func SplitProperty(raw json.RawMessage, name string, dst any) (json.RawMessage, []string) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, []string{"$: " + err.Error()}
	}
	if field, ok := result[name]; ok {
		if err := json.Unmarshal(field, dst); err != nil {
			return nil, []string{name + ": " + err.Error()}
		}
		delete(result, name)
	}
	rest, err := json.Marshal(result)
	if err != nil {
		return nil, []string{"$: " + err.Error()}
	}
	return rest, nil
}

// TranslateNeed maps the template's need onto the Need kindling stores and
// acts on, with the meanings its fields document.
func TranslateNeed(in Need) ledger.Need {
	n := ledger.Need{
		Kind: in.Kind, Summary: in.Missing, Issue: Deref(in.Issue), Tools: in.Commands,
		State: Deref(in.State), Suggest: Deref(in.Suggest), Category: Deref(in.Category), Scope: Deref(in.Scope), Do: Deref(in.Steps),
	}
	switch in.Kind {
	case ledger.NeedHandover:
		n.What, n.Why = Deref(in.Tried), Deref(in.Concluded)
	case ledger.NeedEnvironment:
		// The template asks an environment need for nothing but the commands.
		n.What = in.Missing
		n.Why = "The development shell lacks " + strings.Join(in.Commands, ", ") + "."
	default:
		n.What, n.Why = Deref(in.Blocks), Deref(in.Why)
	}
	return n
}

// TranslateFollowUps turns follow-ups into drafts. A key in parent_draft or
// after becomes the one-based position of an earlier follow-up, and one that
// names no earlier follow-up is refused with its path under prefix. What a
// draft must satisfy to be filed is left to checkDrafts.
//
// Deliberate duplication: findingDraft in kindling/internal/control/jobs/review/judge.go
// renders drafts from verified findings. This path preserves the author's
// draft text and metadata. Revisit if both sources need the same body layout
// or a third role produces drafts.
func TranslateFollowUps(prefix string, in []FollowUp, inForce []issue.Draft) ([]issue.Draft, []string) {
	var problems []string
	positions := map[string]int{}
	drafts := make([]issue.Draft, 0, len(in))
	for i, f := range in {
		earlier := func(path, key string) int {
			at, ok := positions[key]
			if !ok {
				problems = append(problems, fmt.Sprintf("%s[%d].%s: %q names no earlier follow-up", prefix, i, path, key))
			}
			return at
		}
		d := issue.Draft{
			Key: f.Key, Title: f.Title, Body: f.Body, Kind: f.Kind,
			Areas: NonNil(f.Areas), Parent: Deref(f.Parent),
			After: []int{}, BlockedBy: NonNil(f.BlockedBy), Blocks: NonNil(f.Blocks),
			KindlingChange: MentionsKindling(f.Title, f.Body),
			Workflow:       f.Workflow,
		}
		// The template has no field for the classification. A follow-up returned
		// unchanged keeps what was recorded for its key, true or false, because a
		// fixer may have set it against the text. Any other follow-up is
		// classified from its current title and body alone.
		if i := slices.IndexFunc(inForce, func(k issue.Draft) bool {
			return k.Key == f.Key && k.Title == f.Title && k.Body == f.Body
		}); i >= 0 {
			d.KindlingChange = inForce[i].KindlingChange
		}
		if f.ParentDraft != nil {
			d.ParentDraft = earlier("parent_draft", *f.ParentDraft)
		}
		for j, key := range f.After {
			d.After = append(d.After, earlier(fmt.Sprintf("after[%d]", j), key))
		}
		if _, used := positions[f.Key]; !used {
			positions[f.Key] = i + 1
		}
		drafts = append(drafts, d)
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return drafts, nil
}

func NonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// WriteAuthorDrafts shows the drafts in force of o's author, which its result
// replaces. The implementer's result names follow-ups by key, so it is shown
// them so.
func WriteAuthorDrafts(b *strings.Builder, o issue.Snapshot) {
	drafts := o.AuthorDrafts()
	if o.AuthorRole() != config.RoleImplementer {
		issue.WriteDrafts(b, drafts, "Your result's drafts replace these whole. Return each one that still applies, with its key unchanged.")
		return
	}
	if len(drafts) == 0 {
		return
	}
	text, _ := json.MarshalIndent(RenderFollowUps(drafts), "", "  ")
	// The implementer's result field is follow_ups.
	fmt.Fprintf(b, "\n## Follow-ups in force\n\n```json\n%s\n```\n\n%s\n", text, "Your result's follow_ups replace these whole. Return each one that still applies, with its key unchanged.")
}

// RenderFollowUps is TranslateFollowUps reversed: the drafts in the form of the
// template's follow_up group, with each position named by its draft's key, so
// that a brief shows an agent what its result is to contain.
func RenderFollowUps(drafts []issue.Draft) []map[string]any {
	keys := func(positions []int) []string {
		out := []string{}
		for _, p := range positions {
			out = append(out, drafts[p-1].Key)
		}
		return out
	}
	out := make([]map[string]any, 0, len(drafts))
	for _, d := range drafts {
		f := map[string]any{
			"key": d.Key, "title": d.Title, "body": d.Body, "kind": d.Kind,
			"areas": NonNil(d.Areas), "parent": nil, "parent_draft": nil,
			"after": keys(d.After), "blocked_by": NonNil(d.BlockedBy), "blocks": NonNil(d.Blocks),
			"workflow": d.Workflow,
		}
		if d.Parent != 0 {
			f["parent"] = d.Parent
		}
		if d.ParentDraft != 0 {
			f["parent_draft"] = drafts[d.ParentDraft-1].Key
		}
		out = append(out, f)
	}
	return out
}
