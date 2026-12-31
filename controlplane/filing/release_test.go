package filing

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

// Reject accepting a forged origin or inventing a source for an App issue.
func TestReleasePlannerOriginSource(t *testing.T) {
	const app = 42
	marker := issues.Marker(issues.ToolPrefix, OriginKind, "90-investigation-id/gateway")
	filer := &Filer{}
	for _, tc := range []struct {
		name   string
		author int64
		body   string
		want   int
	}{
		{"App draft", app, "Issue body.\n\n" + marker, 90},
		{"forged marker", 7, "Issue body.\n\n" + marker, 0},
		{"no marker", app, "Issue body.", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := github.Issue{Author: github.Actor{ID: tc.author}, Body: tc.body}
			if got := filer.OriginSource(issue, app); got != tc.want {
				t.Errorf("origin source = %d, want %d", got, tc.want)
			}
		})
	}
}

// A refused blocker must hold its release issue until the hold is released.
// The refusal must not poison another blocker from the same release, whose
// marker must recover a create whose response was lost.
func TestReleaseBlockerFilingRecovery(t *testing.T) {
	f := setup(t, 0)
	f.loadFields()
	draft := makeDraft(t, "candidate-head", "Candidate build failure", "The candidate job passes.")
	b := release.Blocker{Source: home, Key: draft.Key, Title: draft.Title, Body: draft.Body, Priority: "unlisted"}
	for range 8 {
		result, after, err := f.filer.FileReleaseBlocker(t.Context(), b)
		if err != nil || result.Refused || result.Issue != 0 {
			t.Fatalf("intake hold = %+v, %v", result, err)
		}
		if f.label(home) == issues.ActionNeededLabel {
			break
		}
		f.now = f.now.Add(after)
	}
	if f.label(home) != issues.ActionNeededLabel {
		t.Fatal("no intake hold was posted on the release issue")
	}
	f.reopen(0)
	f.removeHold()
	result, _, err := f.filer.FileReleaseBlocker(t.Context(), b)
	if err != nil || !result.Refused {
		t.Fatalf("released refusal = %+v, %v", result, err)
	}

	b.Key, b.Priority = "final-head", "p0"
	b.Title, _ = field.NewLine("Final qualification failure", field.LineCap)
	f.api.IssueOutcomes = []string{"lost"}
	result, after, err := f.filer.FileReleaseBlocker(t.Context(), b)
	if err != nil || result.Issue != 0 || result.Refused || after <= 0 {
		t.Fatalf("expected a pending create, got %+v, %s, %v", result, after, err)
	}
	f.now = f.now.Add(after)
	f.reopen(0)
	result, _, err = f.filer.FileReleaseBlocker(t.Context(), b)
	if err != nil || result.Issue != 100 || result.Refused {
		t.Fatalf("create recovery = %+v, %v", result, err)
	}
	f.reopen(0)
	result, _, err = f.filer.FileReleaseBlocker(t.Context(), b)
	if err != nil || result.Issue != 100 || len(f.api.Created) != 1 {
		t.Fatalf("repeated filing = %+v, %v, creates %v", result, err, f.api.Created)
	}
	posted := f.api.Created[0]
	marker := issues.FilingMarker(issues.ToolPrefix, OriginKind, "7/final-head", issues.FilingOrigin{})
	if !strings.Contains(posted.Body, marker) || f.api.FieldValues[100]["Priority"] != "p0" {
		t.Fatalf("blocker = %+v, fields %v", posted, f.api.FieldValues[100])
	}
}
