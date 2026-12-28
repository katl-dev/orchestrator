package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Reject a status response that drops issue jobs from the installed client's
// view after the service updates or shows them twice to a current client.
func TestStatusResponseKeepsJobsForInstalledClient(t *testing.T) {
	s := slotFixture(3)
	start := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	s.synced = true
	s.running[7] = &job{Kind: "implement", Role: "implementer", Profile: "one/a/low", Started: start}
	s.running[9] = &job{Kind: "rebase", Started: start}
	s.window = &job{Kind: "window-review", Started: start}
	s.status[7] = IssueState{Number: 7, Spend: 1.50}
	s.status[9] = IssueState{Number: 9}
	s.status[12] = IssueState{Number: 12}
	s.holdLocked(7)
	s.holdLocked(windowJob)

	w := httptest.NewRecorder()
	s.serveStatus(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status response = %d, want 200", w.Code)
	}
	var installed struct {
		SlotsUsed int `json:"slots_used"`
		Issues    []struct {
			Number int     `json:"number"`
			Spend  float64 `json:"spend"`
			Job    *struct {
				Kind    string    `json:"kind"`
				Role    string    `json:"role"`
				Profile string    `json:"profile"`
				Started time.Time `json:"started"`
			} `json:"job"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &installed); err != nil {
		t.Fatal(err)
	}
	if installed.SlotsUsed != 2 || len(installed.Issues) != 3 {
		t.Fatalf("installed client decoded %+v", installed)
	}
	for _, issue := range installed.Issues {
		switch issue.Number {
		case 7:
			j := issue.Job
			if j == nil || j.Kind != "implement" || j.Role != "implementer" || j.Profile != "one/a/low" || !j.Started.Equal(start) || issue.Spend != 1.50 {
				t.Errorf("installed client's held job = %+v, spend = %.2f", j, issue.Spend)
			}
		case 9:
			if j := issue.Job; j == nil || j.Kind != "rebase" || !j.Started.Equal(start) {
				t.Errorf("installed client's slotless job = %+v", j)
			}
		case 12:
			if issue.Job != nil {
				t.Errorf("installed client got a job for idle issue 12: %+v", issue.Job)
			}
		default:
			t.Errorf("installed client got unexpected issue %d", issue.Number)
		}
	}
	current, err := DecodeStatus(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !current.Synced || len(current.SlotRows) != 3 || len(current.SlotlessJobs) != 1 || len(current.LegacyJobs) != 0 || len(current.Issues) != 3 {
		t.Fatalf("current client decoded %+v", current)
	}
}
