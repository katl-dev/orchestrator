package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/api"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject a status response that drops issue jobs from the installed client's
// view after the service updates or shows them twice to a current client.
func TestStatusResponseKeepsJobsForInstalledClient(t *testing.T) {
	s := slotFixture(3)
	start := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	s.revisit.Await(nil)
	s.running[7] = &attempt.Job{Kind: "implement", Role: "implementer", Profile: "one/a/low", Started: start}
	s.running[9] = &attempt.Job{Kind: "rebase", Started: start}
	s.window = &attempt.Job{Kind: "window-review", Started: start}
	s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{
		Issue:  github.Issue{Number: 7},
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{Role: config.RoleImplementer, Cost: 1.50}}},
	}}}, decide.Action{})
	s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 9}}}}, decide.Action{})
	s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 12}}}}, decide.Action{})
	takeSlot(t, s, 7)
	takeSlot(t, s, windowJob)

	w := httptest.NewRecorder()
	api.Handler(api.Backend{Snapshot: s.snapshot}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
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
	for _, item := range installed.Issues {
		switch item.Number {
		case 7:
			j := item.Job
			if j == nil || j.Kind != "implement" || j.Role != "implementer" || j.Profile != "one/a/low" || !j.Started.Equal(start) || item.Spend != 1.50 {
				t.Errorf("installed client's held job = %+v, spend = %.2f", j, item.Spend)
			}
		case 9:
			if j := item.Job; j == nil || j.Kind != "rebase" || !j.Started.Equal(start) {
				t.Errorf("installed client's slotless job = %+v", j)
			}
		case 12:
			if item.Job != nil {
				t.Errorf("installed client got a job for idle issue 12: %+v", item.Job)
			}
		default:
			t.Errorf("installed client got unexpected issue %d", item.Number)
		}
	}
	current, err := status.Decode(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !current.Synced || len(current.SlotRows) != 3 || len(current.SlotlessJobs) != 1 || len(current.LegacyJobs) != 0 || len(current.Issues) != 3 {
		t.Fatalf("current client decoded %+v", current)
	}
}

// Reject reading a job's fields without its lock, which the race detector
// reports, and reading them more than once for one row, which can pair the
// activity of one attempt with the role or profile of another.
func TestSnapshotReadsRunningJobConsistently(t *testing.T) {
	s := slotFixture(1)
	attempts := []ledger.Attempt{
		{Role: config.RoleImplementer, Profile: "one/a/low", Started: time.Unix(1, 0)},
		{Role: config.RoleFixer, Profile: "two/c/low", Started: time.Unix(2, 0)},
	}
	stop := make(chan struct{})
	startJob(t, s, t.Context(), 7, func(_ context.Context, j *attempt.Job) error {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return nil
			default:
			}
			restore := j.ShowStep("running checks")
			j.NoteAttempt(&attempts[i%2])
			if i%3 == 0 {
				j.NoteAttempt(nil)
			}
			restore()
		}
	})
	defer s.inflight.Wait()
	defer close(stop)

	for range 2000 {
		rows := s.snapshot().SlotRows
		if len(rows) != 1 || rows[0].Job == nil {
			t.Fatalf("slot rows = %+v, want the running job", rows)
		}
		row := rows[0].Job
		switch {
		case row.Role == "" && row.Profile == "" && !strings.Contains(row.Activity, "("): // a mechanical step
		case row.Role == attempts[0].Role && row.Profile == attempts[0].Profile && row.Activity == status.RoleActivity(row.Role, row.Profile):
		case row.Role == attempts[1].Role && row.Profile == attempts[1].Profile && row.Activity == status.RoleActivity(row.Role, row.Profile):
		default:
			t.Fatalf("status mixes two states of the job: %+v", row)
		}
	}
}
