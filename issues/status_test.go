package issues

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/measures"
)

func TestRenderStatusBlockers(t *testing.T) {
	blockers := []Blocker{
		{Number: 19, Title: "Supply credentials", NotWorked: NotWorkedActionNeeded, Linked: "The runner needs access."},
		{Number: 3, Title: "Choose a profile", NotWorked: NotWorkedSkipped, Linked: "The profile is required.\nThe attempt cannot start without it."},
		{Number: 8, Title: "Record the attempt"},
	}
	status := Status{Prefix: "kindling", Key: "status-step", Blockers: blockers, InCycle: true}
	before := slices.Clone(blockers)

	got := renderStatus(t, status)
	if again := renderStatus(t, status); again != got {
		t.Fatalf("rendering changed between calls:\n%s\n%s", got, again)
	}
	if !slices.Equal(blockers, before) {
		t.Fatalf("rendering changed caller's blockers from %v to %v", before, blockers)
	}
	status.Blockers = []Blocker{blockers[1], blockers[2], blockers[0]}
	if reordered := renderStatus(t, status); reordered != got {
		t.Fatalf("reordered blockers changed rendering:\n%s\n%s", got, reordered)
	}

	want := `**Status.**

This issue waits on these open blockers.

- #3 Choose a profile The orchestrator skips this blocker.

  The control loop linked it for this reason.
  The profile is required.
  The attempt cannot start without it.
- #8 Record the attempt
- #19 Supply credentials This blocker needs maintainer action before work resumes.

  The control loop linked it for this reason.
  The runner needs access.

This issue is in a dependency cycle and waits until a link in the cycle is removed.

`
	if !strings.HasPrefix(got, want) {
		t.Errorf("status = %q, want prefix %q", got, want)
	}
	status.InCycle = false
	if withoutCycle := renderStatus(t, status); strings.Contains(withoutCycle, "dependency cycle") {
		t.Errorf("acyclic status says it is in a cycle:\n%s", withoutCycle)
	}
}

func TestRenderStatusMarker(t *testing.T) {
	const key = "issue #42/status"
	body := renderStatus(t, Status{Prefix: "kindling", Key: key})
	content, lastLine, _ := strings.Cut(body, "\n\n<!--")
	if content == body {
		t.Fatalf("status lacks a marker after a blank line:\n%s", body)
	}
	match := regexp.MustCompile(`^<!-- kindling:status ([A-Za-z0-9+/=]+) -->$`).FindStringSubmatch("<!--" + lastLine)
	if match == nil {
		t.Fatalf("status has no marker on its last line:\n%s", body)
	}
	data, err := base64.StdEncoding.DecodeString(match[1])
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Version int    `json:"version"`
		Key     string `json:"key"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Version != 1 || decoded.Key != key {
		t.Errorf("marker = %+v, want version 1 and key %q", decoded, key)
	}
}

func TestRenderStatusEmpty(t *testing.T) {
	got := renderStatus(t, Status{Prefix: "seter", Key: "empty"})
	want := "**Status.**\n\nThis issue waits on no open blocker.\n\n**Attempts.**\n\nThis issue has no attempts.\n\n<!-- seter:status "
	if !strings.HasPrefix(got, want) {
		t.Errorf("empty status = %q, want prefix %q", got, want)
	}
}

func TestRenderStatusAttempts(t *testing.T) {
	got := renderStatus(t, Status{
		Prefix: "seter",
		Key:    "attempts",
		Attempts: []Attempt{
			{Attempt: measures.Attempt{Role: "reviewer", Profile: "review-profile", Outcome: measures.OutcomeDone}},
			{Attempt: measures.Attempt{Role: "implementer", Profile: "author-profile", Outcome: measures.OutcomeFailed}},
			{Attempt: measures.Attempt{Role: "implementer", Profile: "author-profile", Outcome: measures.OutcomeStopped, Need: "prerequisite"}, Link: "https://example.org/issues/42#need"},
		},
	})
	for _, want := range []string{
		"| Generation | Role | Profile | State | Outcome | Need | Granted (UTC) | Ended (UTC) | Tokens | Rates (USD per million) | Issue share (USD) | Spend (USD) |",
		"| reviewer | review-profile |  | done |",
		"| implementer | author-profile |  | failed |",
		"| implementer | author-profile |  | stopped | `prerequisite` [statement](https://example.org/issues/42#need) |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status = %q, want %q", got, want)
		}
	}
}

func TestRenderStatusRejectsInvalidAttempts(t *testing.T) {
	const link = "https://example.org/issues/42#need"
	for _, tt := range []struct {
		name    string
		attempt Attempt
	}{
		{"unknown outcome", Attempt{Attempt: measures.Attempt{Outcome: "blocked"}}},
		{"missing link", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeStopped, Need: "prerequisite"}}},
		{"missing need", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeStopped}, Link: link}},
		{"prose need", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeStopped, Need: "two words"}, Link: link}},
		{"need on done", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeDone, Need: "prerequisite"}}},
		{"link on failed", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeFailed}, Link: link}},
		{"relative link", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeStopped, Need: "prerequisite"}, Link: "/issues/42"}},
		{"insecure link", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeStopped, Need: "prerequisite"}, Link: "http://example.org/issues/42"}},
		{"hostless link", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeStopped, Need: "prerequisite"}, Link: "https:///issues/42"}},
		{"link with space", Attempt{Attempt: measures.Attempt{Outcome: measures.OutcomeStopped, Need: "prerequisite"}, Link: link + " reason"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RenderStatus(Status{Prefix: "seter", Key: "status", Attempts: []Attempt{tt.attempt}})
			if got != "" || err == nil {
				t.Errorf("RenderStatus = %q, %v, want only an error", got, err)
			}
		})
	}
}

func TestRenderStatusRejectsInvalidState(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status Status
	}{
		{"empty prefix", Status{Key: "status"}},
		{"empty key", Status{Prefix: "seter"}},
		{"unknown blocker reason", Status{Prefix: "seter", Key: "status", Blockers: []Blocker{{Number: 8, NotWorked: "unknown"}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RenderStatus(tt.status)
			if got != "" || err == nil {
				t.Errorf("RenderStatus = %q, %v, want only an error", got, err)
			}
		})
	}
}

func renderStatus(t *testing.T, status Status) string {
	t.Helper()
	body, err := RenderStatus(status)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
