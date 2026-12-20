package filing

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

// Rejects a lookup that ignores closed issues, trusts a foreign author, or
// chooses a later App-authored issue ahead of the earlier one.
func TestFilingRecoversClosedIssueByAppMarker(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	marker := issues.Marker(issues.ToolPrefix, originKind, "90/gateway")
	f.api.mu.Lock()
	f.api.issues = []testIssue{{postedIssue: postedIssue{Number: 98, Body: marker}, authorID: 1, state: "CLOSED"}}
	f.api.issueOutcomes = []string{"closed"}
	f.api.afterWrite = func(write string) {
		if write == "issue" {
			f.api.issues = append(f.api.issues, testIssue{postedIssue: postedIssue{Number: 101, Body: marker}, authorID: appID, state: "CLOSED"})
		}
	}
	f.api.mu.Unlock()
	b := batch(draft)
	intent := f.now
	result, _ := f.file(b)
	if result.State != Filing {
		t.Fatalf("lost response settled early: %+v", result)
	}
	f.reopen(0)
	result, _ = f.until(b, filed)
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	if !slices.Equal(result.Issues, []int{100}) || !slices.Equal(f.api.writes, []string{"issue", "parent-100"}) ||
		len(f.api.lookups) != 1 || !f.api.lookups[0].Equal(intent.Add(-5*time.Minute)) {
		t.Errorf("result %+v, writes %v, lookup cutoffs %v", result, f.api.writes, f.api.lookups)
	}
}

// Rejects creating again in an unknown window or using a release twice,
// including when the process stops after saving the permitted POST's intent.
func TestFilingReleasePermitsAtMostOneMoreCreate(t *testing.T) {
	for _, outcome := range []string{"success", "found on release", "second response lost", "restart before POST"} {
		t.Run(outcome, func(t *testing.T) {
			f := setup(t, 0)
			f.api.mu.Lock()
			f.api.issueOutcomes = []string{"missing"}
			if outcome == "second response lost" {
				f.api.issueOutcomes = append(f.api.issueOutcomes, "missing")
			}
			f.api.mu.Unlock()
			b := batch(makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline."))
			raised := func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel }
			f.until(b, raised)
			f.file(b)
			f.api.mu.Lock()
			if !slices.Equal(f.api.writes, []string{"issue", "comment-7", "label-7"}) || len(f.api.lookups) != 5 {
				t.Errorf("unexpected writes/lookups while held: %v, %v", f.api.writes, f.api.lookups)
			}
			statement := f.api.comments[home][0].body
			for _, want := range []string{"90/gateway", "Gateway timeout", "open and closed", "2026-10-01T11:55:00Z", "one more lookup", "later one as a duplicate"} {
				if !strings.Contains(statement, want) {
					t.Errorf("statement is missing %q: %s", want, statement)
				}
			}
			f.api.mu.Unlock()
			f.removeHold()
			if outcome == "found on release" {
				f.api.mu.Lock()
				f.api.issues = append(f.api.issues, testIssue{
					postedIssue: f.api.created[0], authorID: appID, state: "CLOSED",
				})
				f.api.mu.Unlock()
			}
			f.reopen(0)

			if outcome == "restart before POST" {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				writes := 0
				stop := f.store.Subscribe(func(key controlplane.Key) {
					if key.Kind == controlplane.Filing {
						writes++
						if writes == 2 { // The release and then the new intent.
							cancel()
						}
					}
				})
				_, _, err := f.filer.File(ctx, b)
				stop()
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected interruption between intent and POST, got %v", err)
				}
				f.reopen(0)
			} else {
				result, _ := f.file(b)
				want := Filing
				if outcome == "success" || outcome == "found on release" {
					want = Filed
				}
				if result.State != want {
					t.Fatalf("release result = %+v, want %s", result, want)
				}
			}
			f.api.mu.Lock()
			if len(f.api.lookups) != 6 {
				t.Errorf("release did not permit exactly one additional lookup before POST: %v", f.api.lookups)
			}
			f.api.mu.Unlock()
			if outcome == "success" || outcome == "found on release" {
				f.api.mu.Lock()
				defer f.api.mu.Unlock()
				wantAttempts := 2
				if outcome == "found on release" {
					wantAttempts = 1
				}
				if len(f.api.created) != wantAttempts || len(f.api.comments[home]) != 1 {
					t.Fatalf("release writes = %v", f.api.writes)
				}
				return
			}
			f.until(b, raised)
			f.file(b)
			f.api.mu.Lock()
			defer f.api.mu.Unlock()
			wantAttempts := 2
			if outcome == "restart before POST" {
				wantAttempts = 1
			}
			if len(f.api.created) != wantAttempts || len(f.api.comments[home]) != 2 {
				t.Errorf("second unknown window writes = %v", f.api.writes)
			}
		})
	}
}

// Rejects partial filing and a new refusal hold on every release.
func TestFilingRefusesWholeBatchAndRevalidatesOnRelease(t *testing.T) {
	for _, tt := range []struct {
		name     string
		cap      int
		raiseCap bool
		edit     func(*Draft)
	}{
		{name: "over cap", cap: 1},
		{name: "cap raised", cap: 1, raiseCap: true},
		{name: "invalid final key", edit: func(d *Draft) { d.Key = "bad--key" }},
		{name: "duplicate final key", edit: func(d *Draft) { d.Key = "gateway" }},
		{name: "invalid final kind", edit: func(d *Draft) { d.Kind = "epic" }},
		{name: "invalid final priority", edit: func(d *Draft) { d.Priority = "unlisted" }},
		{name: "missing final title", edit: func(d *Draft) { d.Title = field.Line{} }},
		{name: "missing final body", edit: func(d *Draft) { d.Body = field.Prose{} }},
		{name: "missing final section", edit: func(d *Draft) { d.Body, _ = field.NewProse("No acceptance criteria here.", field.ProseCap) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := setup(t, tt.cap)
			draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
			other := makeDraft(t, "archive", "Log archival", "Rotated journal files are compressed.")
			if tt.edit != nil {
				tt.edit(&other)
			}
			b := batch(draft, other)
			f.until(b, func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
			f.api.mu.Lock()
			if !slices.Equal(f.api.writes, []string{"comment-7", "label-7"}) ||
				!strings.Contains(f.api.comments[home][0].body, "File by hand") {
				t.Errorf("refusal writes = %v, comments = %+v", f.api.writes, f.api.comments)
			}
			f.api.mu.Unlock()
			f.removeHold()

			if tt.raiseCap {
				f.reopen(2)
				result, _ := f.until(b, filed)
				if !slices.Equal(result.Issues, []int{100, 101}) {
					t.Fatalf("raised cap result = %+v", result)
				}
				return
			}
			for range 2 {
				result, after := f.file(b)
				if result.State != Refused || after != 0 {
					t.Fatalf("persistent refusal = %+v, %s", result, after)
				}
				f.reopen(tt.cap)
			}
			f.api.mu.Lock()
			defer f.api.mu.Unlock()
			if !slices.Equal(f.api.writes, []string{"comment-7", "label-7"}) {
				t.Errorf("release repeated the refusal: %v", f.api.writes)
			}
		})
	}
}

// Rejects rechecking the cap on a partly filed batch or skipping the cap as
// soon as any draft has a saved decision.
func TestFilingKeepsDecidedBatchUnderLoweredCap(t *testing.T) {
	first := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	second := makeDraft(t, "archive", "Log archival", "Rotated journal files are compressed.")
	third := makeDraft(t, "allocate", "Allocate stripes", "Arrange disk sectors into parity stripes.")

	t.Run("partly filed", func(t *testing.T) {
		f := setup(t, 20)
		f.api.mu.Lock()
		// Lose the second create response so the pass pauses after saving the first issue.
		f.api.issueOutcomes = []string{"", "closed"}
		f.api.mu.Unlock()
		b := batch(first, second, third)
		f.until(b, func(r Result) bool { return r.Issues[0] != 0 && !filed(r) })

		f.reopen(2)
		result, _ := f.until(b, filed)
		if !slices.Equal(result.Issues, []int{100, 101, 102}) {
			t.Errorf("filed issues = %v, want one issue per draft", result.Issues)
		}
		if f.label(home) == issues.ActionNeededLabel {
			t.Error("home acquired Action needed")
		}
		f.api.mu.Lock()
		defer f.api.mu.Unlock()
		if slices.Contains(f.api.writes, "comment-7") || slices.Contains(f.api.writes, "label-7") {
			t.Errorf("filing wrote a refusal hold: %v", f.api.writes)
		}
	})

	t.Run("grown batch", func(t *testing.T) {
		f := setup(t, 2)
		b := batch(first, second)
		f.until(b, filed)

		f.reopen(2)
		b.Drafts = append(b.Drafts, third)
		f.until(b, func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
	})
}

// Rejects raising a second statement or adding the label again when its
// first write landed but the gate checkpoint failed.
func TestFilingHoldRecoversEachWriteAcrossRestart(t *testing.T) {
	for _, write := range []string{"comment-7", "label-7"} {
		t.Run(write, func(t *testing.T) {
			f := setup(t, 1)
			draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
			second := draft
			second.Key = "other"
			b := batch(draft, second)
			restore := f.failSaveAfter(write, "decisions")
			for range 5 {
				_, delay, err := f.filer.File(t.Context(), b)
				if err != nil {
					if !strings.Contains(err.Error(), "lost save") {
						t.Fatal(err)
					}
					restore()
					break
				}
				f.now = f.now.Add(delay)
			}
			f.until(b, func(r Result) bool { return r.State == Held && f.label(home) == issues.ActionNeededLabel })
			// A label whose checkpoint failed must be observed and settle
			// before release.
			f.file(b)
			f.removeHold()
			result, _ := f.file(b)
			if result.State != Refused {
				t.Fatalf("released refusal = %+v", result)
			}
			f.api.mu.Lock()
			defer f.api.mu.Unlock()
			if !slices.Equal(f.api.writes, []string{"comment-7", "label-7"}) {
				t.Errorf("hold writes repeated: %v", f.api.writes)
			}
		})
	}
}

// Rejects stopping the watch when a batch finishes and deleting a comment
// from someone else that carries the same marker.
func TestFilingWatchesMatchedCommentAfterFiled(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	f.seed(21, draft, 1, time.Time{})
	f.api.mu.Lock()
	f.api.hideComment = true
	f.api.mu.Unlock()
	b := batch(draft)
	result, after := f.until(b, filed)
	if after <= 0 || !slices.Equal(result.Issues, []int{21}) {
		t.Fatalf("filed result has no comment watch: %+v, %s", result, after)
	}
	f.api.mu.Lock()
	f.api.comments[21][0].hidden = false
	foreign := f.api.comments[21][0]
	foreign.id, foreign.authorID = 99, 1
	f.api.comments[21] = append(f.api.comments[21], foreign)
	f.api.mu.Unlock()
	restore := f.failSaveAfter("delete-comment", "filings")
	f.now = f.now.Add(after)
	_, _, err := f.filer.File(t.Context(), b)
	if err == nil || !strings.Contains(err.Error(), "lost save") {
		t.Fatalf("watch checkpoint failure = %v", err)
	}
	restore()
	f.file(b)
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	if !slices.Equal(f.api.writes, []string{"comment-21", "comment-21", "delete-comment"}) ||
		len(f.api.comments[21]) != 2 || f.api.comments[21][0].id != 2 || f.api.comments[21][1].id != 99 {
		t.Errorf("stray cleanup = %v, comments %+v", f.api.writes, f.api.comments[21])
	}
}

// A split has its own filing identity even when a similar issue exists.
// Losing the create response and finding a closed part must settle to that
// part, rather than adopt the similar issue or create another.
func TestDistinctFilingRecoversClosedPart(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "split-2", "Gateway timeout", "HTTP requests stop after their deadline.")
	f.api.mu.Lock()
	f.api.issues = []testIssue{{postedIssue: postedIssue{Number: 98, Title: draft.Title.Markdown(), Body: draft.Body.Markdown()}, authorID: appID, state: "OPEN"}}
	f.api.issueOutcomes = []string{"closed"}
	f.api.mu.Unlock()
	b := batch(draft)
	b.Distinct = true
	result, _ := f.file(b)
	if result.State != Filing {
		t.Fatalf("lost response settled early: %+v", result)
	}
	f.reopen(0)
	result, _ = f.until(b, filed)
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	if !slices.Equal(result.Issues, []int{100}) || f.api.corpusScans != 0 || !slices.Equal(f.api.writes, []string{"issue", "parent-100"}) {
		t.Fatalf("distinct filing = %+v, scans %d, writes %v", result, f.api.corpusScans, f.api.writes)
	}
}
