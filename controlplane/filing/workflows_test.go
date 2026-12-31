package filing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

func operatorWorkflow(command string) *roles.OperatorWorkflow {
	return &roles.OperatorWorkflow{
		Start:    "An installed CLI.",
		Commands: command,
		Progress: "The request completes.",
		Errors:   "Retry after correcting the input.",
		End:      "The requested state is visible.",
	}
}

func checkOriginal(t *testing.T, f *fixture, number, from int, d Draft) {
	t.Helper()
	got, err := f.filer.Workflows(t.Context(), number)
	if err != nil || got.Original == nil || got.Original.Source != from || got.Original.Key != d.Key {
		t.Fatalf("original for #%d = %+v, %v", number, got, err)
	}
	if d.Workflow == nil {
		if got.Original.Workflow != nil {
			t.Fatalf("unexpected workflow: %+v", got.Original.Workflow)
		}
	} else if got.Original.Workflow == nil || *got.Original.Workflow != *d.Workflow {
		t.Fatalf("original workflow = %+v, want %+v", got.Original.Workflow, d.Workflow)
	}
}

// Rejects decoding a filing for an unrelated standing issue.
func TestFilingWorkflowSkipsUnrelatedRecords(t *testing.T) {
	f := setup(t, 0)
	for _, row := range []struct {
		id, data string
	}{
		{"1", `{"drafts":{"original":{"standing":7}}}`},
		{"2", `{"drafts":{"unrelated":{"standing":9,"labels":"x"}}}`},
	} {
		key := controlplane.Key{Kind: controlplane.Filing, ID: row.id}
		if _, err := f.store.Write(t.Context(), key, controlplane.Change{Data: []byte(row.data)}); err != nil {
			t.Fatal(err)
		}
	}
	checkOriginal(t, f, 7, 1, Draft{Key: "original"})
}

// Rejects treating an investigation-scoped filing ID as malformed when
// looking up the original filing of either an ordinary issue or a follow-up.
func TestFilingWorkflowLookupIncludesSpikeBatches(t *testing.T) {
	f := setup(t, 0)
	ordinary := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	ordinary.Workflow = operatorWorkflow("seter logs")
	followup := makeDraft(t, strings.Repeat("a", 64), "Log archival", "Rotated journal files are compressed.")
	f.until(batch(ordinary), filed)
	f.until(Batch{Source: home, Home: home, Investigation: "attempt-id", Drafts: []Draft{followup}}, filed)
	f.reopen(0)
	checkOriginal(t, f, 100, source, ordinary)
	checkOriginal(t, f, 101, home, followup)
}

// Rejects marking every task, dropping area or defect labels, tying the
// workflow to planning mode, or losing an unmarked workflow at filing.
func TestFilingWorkflowCreatesWithConfiguredLabels(t *testing.T) {
	for _, mapped := range []bool{true, false} {
		t.Run(fmt.Sprint(mapped), func(t *testing.T) {
			f := setup(t, 0)
			f.userFacing = mapped
			f.reopen(0)
			ordinary := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
			ordinary.Workflow = operatorWorkflow("seter logs @operator")
			ordinary.Areas = []string{"core"}
			defect := makeDraft(t, "disk", "Disk allocation", "The backing volume reclaims unused blocks.")
			defect.Workflow, defect.Defect = operatorWorkflow("seter disk reclaim"), true
			designer := makeDraft(t, "archive", "Log archival", "Rotated journal files are compressed.")
			designer.Workflow, designer.NoPlan = operatorWorkflow("seter archive"), true
			unrelated := makeDraft(t, "cache", "Cache accounting", "Counters track internal lookups.")
			unrelated.NoPlan = true
			b := batch(ordinary, defect, designer, unrelated)
			result, _ := f.until(b, filed)
			if !slices.Equal(result.Issues, []int{100, 101, 102, 103}) {
				t.Fatalf("result = %+v", result)
			}
			f.reopen(0)
			for i, draft := range b.Drafts {
				checkOriginal(t, f, result.Issues[i], source, draft)
			}
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			wantLabels := [][]string{{"task", "area/Core"}, {"bug"}, {"task", issues.NoPlanLabel}, {"task", issues.NoPlanLabel}}
			for i, got := range f.api.Created {
				draft := b.Drafts[i]
				wantBody := draft.Body.Markdown()
				if draft.Workflow != nil {
					wantBody = draft.Workflow.Markdown() + wantBody
					if mapped {
						wantLabels[i] = append(wantLabels[i], "operator-change")
					}
				}
				if !strings.HasPrefix(got.Body, wantBody) || !issues.HasSection(got.Body, "Done when") {
					t.Errorf("created body = %q", got.Body)
				}
				if len(got.Labels) != len(wantLabels[i]) || !slices.Equal(slices.Sorted(slices.Values(got.Labels)), slices.Sorted(slices.Values(wantLabels[i]))) {
					t.Errorf("labels = %v, want %v", got.Labels, wantLabels[i])
				}
			}
		})
	}
}

// Rejects scoring the workflow as part of the submitted draft, mutating a
// match, or making a closed resemblance stand for new work.
func TestFilingWorkflowIntakeMatches(t *testing.T) {
	for _, tc := range []struct {
		name   string
		other  bool
		closed bool
	}{
		{name: "identical"},
		{name: "other open", other: true},
		{name: "closed", closed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, 0)
			f.userFacing = true
			f.reopen(0)
			draft := makeDraft(t, "gateway", "Gateway request timeout", "HTTP gateway requests stop when the gateway deadline expires.")
			draft.Workflow = operatorWorkflow("seter logs")
			// A large unrelated route would dilute the similarity if it
			// entered the scorer instead of the submitted title and body.
			for i := range 60 {
				draft.Workflow.Start += fmt.Sprintf(" configuration-value-%d", i)
			}
			existing := draft
			if tc.other {
				existing = makeDraft(t, "existing", "Gateway request timeout handling", "HTTP gateway requests stop after the gateway deadline expires.")
			}
			var closedAt time.Time
			if tc.closed {
				closedAt = f.now.Add(-time.Hour)
			}
			f.seed(21, existing, 1, closedAt)
			result, _ := f.until(batch(draft), filed)
			want := 21
			if tc.closed {
				want = 100
			}
			if !slices.Equal(result.Issues, []int{want}) {
				t.Fatalf("result = %+v", result)
			}
			if tc.closed {
				checkOriginal(t, f, want, source, draft)
				if !strings.Contains(f.api.Created[0].Body, "Resembles closed issue #21.") || !slices.Contains(f.api.Created[0].Labels, "operator-change") {
					t.Fatalf("closed resemblance = %+v", f.api.Created)
				}
				return
			}
			got, err := f.filer.Workflows(t.Context(), want)
			if err != nil || got.Original != nil || len(got.Proposals) != 1 || got.Proposals[0].Source != source || got.Proposals[0].Key != draft.Key || got.Proposals[0].Workflow == nil || *got.Proposals[0].Workflow != *draft.Workflow {
				t.Fatalf("proposal = %+v, %v", got, err)
			}
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			if !slices.Equal(f.api.Writes, []string{"comment-21"}) || len(f.api.Comments[21]) != 1 ||
				!strings.Contains(f.api.Comments[21][0].Body, draft.Workflow.Markdown()+draft.Body.Markdown()) ||
				f.api.Issues[0].Body != existing.Body.Markdown() {
				t.Fatalf("matched issue writes = %v, comments = %+v", f.api.Writes, f.api.Comments)
			}
		})
	}
}

// Rejects a partial batch and accepting required-section text from the
// workflow in place of the actual acceptance criteria.
func TestFilingRejectsMalformedWorkflowBatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Draft)
	}{
		{"non-task", func(d *Draft) { d.Kind = "design" }},
		{"blank field", func(d *Draft) { d.Workflow.End = " \t" }},
		{"blank line", func(d *Draft) { d.Workflow.Commands = "seter logs\n\nseter logs" }},
		{"comment opener", func(d *Draft) { d.Workflow.Commands = "printf '<!--'" }},
		{"oversized field", func(d *Draft) { d.Workflow.Start = strings.Repeat("a", field.ProseCap+1) }},
		{
			"oversized rendering",
			func(d *Draft) {
				d.Workflow.Start, d.Workflow.End = strings.Repeat("🦀", 3000), strings.Repeat("🦀", 3000)
			},
		},
		{
			"missing acceptance",
			func(d *Draft) {
				d.Workflow.Start = "**Done when:** The request completes."
				d.Body, _ = field.NewProse("No acceptance section.", field.ProseCap)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, 0)
			first := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
			last := makeDraft(t, "archive", "Log archival", "Rotated journal files are compressed.")
			last.Workflow = operatorWorkflow("seter logs")
			tc.edit(&last)
			f.until(batch(first, last), func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
			f.api.Mu.Lock()
			defer f.api.Mu.Unlock()
			if !slices.Equal(f.api.Writes, []string{"comment-7", "label-7"}) {
				t.Fatalf("partial filing: %v", f.api.Writes)
			}
		})
	}
}

// Rejects checking only the workflow or submitted body size, since metadata
// and intake reasons can push the assembled GitHub body over its limit.
func TestFilingRefusesOversizedAssembledBody(t *testing.T) {
	f := setup(t, 0)
	first := makeDraft(t, "archive", "Journal archival", "Rotated logs are compressed.")
	last := makeDraft(t, "gateway", "Gateway request timeout", "HTTP gateway requests stop when the gateway deadline expires.")
	last.Workflow = operatorWorkflow("seter logs")
	neighbor := makeDraft(t, "neighbor", "Gateway request timeout handling", "HTTP gateway requests stop after the gateway deadline expires.")
	for i := range 150 {
		n := 200 + i
		f.seed(n, neighbor, 1, time.Time{})
		last.Decisions = append(last.Decisions, issues.Decision{Number: n, Choice: issues.ChoiceDistinct, Reason: strings.Repeat("🦀", field.LineCap)})
	}
	f.until(batch(first, last), func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(f.api.Writes, []string{"comment-7", "label-7"}) || !strings.Contains(f.api.Comments[home][0].Body, "assembled body exceeds") {
		t.Fatalf("oversized filing: %v, comments %+v", f.api.Writes, f.api.Comments)
	}
}

// Rejects rendering a caller's replacement values after the plan is saved,
// including if the new values would themselves fail validation.
func TestFilingWorkflowReplayUsesSavedWrites(t *testing.T) {
	f := setup(t, 0)
	f.userFacing = true
	f.reopen(0)
	first := makeDraft(t, "archive", "Journal archival", "Rotated logs are compressed.")
	first.Workflow = operatorWorkflow("seter archive")
	first.NoPlan = true
	match := makeDraft(t, "gateway", "Gateway request timeout", "HTTP gateway requests stop when the gateway deadline expires.")
	match.Workflow = operatorWorkflow("seter logs")
	f.seed(21, match, 1, time.Time{})
	b := batch(first, match)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unsubscribe := f.store.Subscribe(func(key controlplane.Key) {
		if key.Kind == controlplane.Filing {
			cancel()
		}
	})
	_, _, err := f.filer.File(ctx, b)
	unsubscribe()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation after deciding, got %v", err)
	}
	f.userFacing = false
	f.reopen(0)
	changed := batch(Draft{Key: first.Key, Workflow: operatorWorkflow("different command")}, Draft{Key: match.Key})
	result, _ := f.until(changed, filed)
	if !slices.Equal(result.Issues, []int{100, 21}) {
		t.Fatalf("result = %+v", result)
	}
	checkOriginal(t, f, 100, source, first)
	got, err := f.filer.Workflows(t.Context(), 21)
	if err != nil || len(got.Proposals) != 1 || got.Proposals[0].Workflow == nil || *got.Proposals[0].Workflow != *match.Workflow {
		t.Fatalf("proposal = %+v, %v", got, err)
	}
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(f.api.Writes, []string{"issue", "comment-21", "parent-100"}) ||
		f.api.Created[0].Title != first.Title.Markdown() ||
		!strings.HasPrefix(f.api.Created[0].Body, first.Workflow.Markdown()+first.Body.Markdown()) ||
		!slices.Contains(f.api.Created[0].Labels, "operator-change") || !slices.Contains(f.api.Created[0].Labels, issues.NoPlanLabel) ||
		!strings.Contains(f.api.Comments[21][0].Body, match.Workflow.Markdown()+match.Body.Markdown()) {
		t.Fatalf("replay writes = %v, issue %+v, comment %+v", f.api.Writes, f.api.Created, f.api.Comments[21])
	}
}

// Rejects assuming a pending App creation has no original workflow when
// observed by admission before the filer has checkpointed its issue number.
func TestFilingWorkflowRecoversPendingOrigin(t *testing.T) {
	for _, lostSave := range []bool{false, true} {
		t.Run(fmt.Sprint(lostSave), func(t *testing.T) {
			f := setup(t, 0)
			draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
			draft.Workflow = operatorWorkflow("seter logs")
			b := batch(draft)
			if lostSave {
				restore := f.failSaveAfter("issue", "filings")
				if _, _, err := f.filer.File(t.Context(), b); err == nil || !strings.Contains(err.Error(), "lost save") {
					t.Fatalf("expected lost checkpoint, got %v", err)
				}
				restore()
			} else {
				f.api.IssueOutcomes = []string{"closed"}
				if result, _ := f.file(b); result.State != Filing || result.Issues[0] != 0 {
					t.Fatalf("unexpected create checkpoint: %+v", result)
				}
				f.reopen(0)
			}
			marker := issues.Marker(issues.ToolPrefix, OriginKind, "90/gateway")
			f.api.Mu.Lock()
			f.api.Issues = append(f.api.Issues, testIssue{PostedIssue: postedIssue{Number: 98, Body: marker}, AuthorID: 1, State: "OPEN"})
			f.api.HideIssueLookup = true
			f.api.Mu.Unlock()
			if got, err := f.filer.Workflows(t.Context(), 98); err != nil || got.Original != nil {
				t.Fatalf("copied foreign marker accepted: %+v, %v", got, err)
			}
			if _, err := f.filer.Workflows(t.Context(), 100); err == nil {
				t.Fatal("pending origin disappeared during a lagging list lookup")
			}
			f.api.Mu.Lock()
			f.api.HideIssueLookup = false
			f.api.Mu.Unlock()
			checkOriginal(t, f, 100, source, draft)
			f.reopen(0)
			// The body is a display. Once checkpointed it may change without
			// replacing the original typed workflow or its source.
			f.api.Mu.Lock()
			f.api.Issues[0].Body = "The maintainer edited the issue."
			f.api.Mu.Unlock()
			checkOriginal(t, f, 100, source, draft)
			result, _ := f.until(batch(Draft{Key: draft.Key}), filed)
			if !slices.Equal(result.Issues, []int{100}) || !slices.Equal(f.api.Writes, []string{"issue", "parent-100"}) {
				t.Fatalf("replay result = %+v, writes = %v", result, f.api.Writes)
			}
		})
	}
}

// Rejects scoring the published workflow in the corpus, letting a proposal
// replace an original or another proposal, and duplicating a matched comment
// after its response was lost.
func TestFilingWorkflowProposalsSurviveRestart(t *testing.T) {
	f := setup(t, 0)
	original := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	original.Workflow = operatorWorkflow("seter logs")
	for i := range 120 {
		original.Workflow.Start += fmt.Sprintf(" configuration-value-%d", i)
	}
	f.until(batch(original), filed)
	f.reopen(0)
	first, second := original, original
	first.Key, second.Key = "proposal-one", "proposal-two"
	first.Workflow = operatorWorkflow("seter logs --first")
	second.Workflow = operatorWorkflow("seter logs --second")
	b := Batch{Source: source + 1, Home: home, Drafts: []Draft{first, second}}
	f.api.Mu.Lock()
	initial := f.api.Issues[0].Body
	f.api.HideComment = true
	f.api.Mu.Unlock()
	result, after := f.file(b)
	if result.State != Filing || after <= 0 {
		t.Fatalf("lost reply result = %+v, %s", result, after)
	}
	f.api.Mu.Lock()
	f.api.Comments[100][0].Hidden = false
	f.api.Mu.Unlock()
	f.reopen(0)
	b.Drafts = []Draft{{Key: first.Key}, {Key: second.Key, Workflow: operatorWorkflow("changed")}}
	f.now = f.now.Add(after)
	result, _ = f.until(b, filed)
	if !slices.Equal(result.Issues, []int{100, 100}) {
		t.Fatalf("matched result = %+v", result)
	}
	f.reopen(0)
	checkOriginal(t, f, 100, source, original)
	got, err := f.filer.Workflows(t.Context(), 100)
	if err != nil || len(got.Proposals) != 2 {
		t.Fatalf("proposals = %+v, %v", got, err)
	}
	for i, draft := range []Draft{first, second} {
		proposal := got.Proposals[i]
		if proposal.Source != b.Source || proposal.Key != draft.Key || proposal.Workflow == nil || *proposal.Workflow != *draft.Workflow {
			t.Errorf("proposal = %+v, want %+v", proposal, draft)
		}
	}
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(f.api.Writes, []string{"issue", "parent-100", "comment-100", "comment-100"}) || f.api.Issues[0].Body != initial || len(f.api.Comments[100]) != 2 {
		t.Fatalf("writes = %v, comments = %+v", f.api.Writes, f.api.Comments)
	}
	for i, draft := range []Draft{first, second} {
		comment := f.api.Comments[100][i].Body
		key, ok := issues.MarkerKey(comment, issues.ToolPrefix, draftKind)
		if !ok || key != fmt.Sprintf("%d/%s", b.Source, draft.Key) || !strings.Contains(comment, draft.Workflow.Markdown()+draft.Body.Markdown()) {
			t.Errorf("comment = %s", comment)
		}
	}
}

// Rejects using a filed draft's old title or acceptance section in place of
// the maintainer's edited issue when excluding the workflow from the corpus.
func TestFilingWorkflowCorpusPreservesIssueEdits(t *testing.T) {
	f := setup(t, 0)
	original := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	original.Workflow = operatorWorkflow("seter logs")
	for i := range 120 {
		original.Workflow.Start += fmt.Sprintf(" configuration-value-%d", i)
	}
	f.until(batch(original), filed)
	f.reopen(0)
	revised := makeDraft(t, "archive", "Journal archival", "Rotated logs are compressed.")
	f.api.Mu.Lock()
	issue := &f.api.Issues[0]
	issue.Title = revised.Title.Markdown()
	issue.Body = strings.Replace(issue.Body, original.Body.Markdown(), revised.Body.Markdown(), 1)
	f.api.Mu.Unlock()
	result, _ := f.until(Batch{Source: source + 1, Home: home, Drafts: []Draft{revised}}, filed)
	if !slices.Equal(result.Issues, []int{100}) {
		t.Fatalf("edited issue did not stand for draft: %+v", result)
	}
}
