package filing

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

// Rejects trusting the create response, replacing other fields, and restoring
// a priority after the settlement checkpoint.
func TestFilingSettlesPriority(t *testing.T) {
	for _, drop := range []bool{false, true} {
		name := "create"
		if drop {
			name = "repair"
		}
		t.Run(name, func(t *testing.T) {
			f := setup(t, 0)
			f.loadFields()
			draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
			draft.Priority = "P1"
			b := batch(draft)
			f.api.Mu.Lock()
			f.api.DropPriority = drop
			f.api.Mu.Unlock()

			result, _ := f.until(b, filed)
			if !slices.Equal(result.Issues, []int{100}) {
				t.Fatalf("filed issues = %v", result.Issues)
			}
			f.api.Mu.Lock()
			created, values := f.api.Created[0], f.api.FieldValues[100]
			want := []string{"issue", "parent-100"}
			if drop {
				want = append(want, "priority-100")
			}
			if !slices.Equal(created.Fields, []github.IssueFieldValue{{FieldID: 8000, Value: "p1"}}) ||
				!slices.Equal(created.Labels, []string{"task"}) || values["Priority"] != "p1" ||
				values["Other"] != "small" || !slices.Equal(f.api.Writes, want) {
				t.Errorf("create = %+v, values = %v, writes = %v", created, values, f.api.Writes)
			}
			f.api.Mu.Unlock()
			assertPriorityRecord(t, f, draft.Key, "p1")
			for _, changed := range []string{"p0", ""} {
				f.api.Mu.Lock()
				if changed == "" {
					delete(values, "Priority")
				} else {
					values["Priority"] = changed
				}
				f.api.Mu.Unlock()
				f.reopen(0)
				f.file(b)
				f.api.Mu.Lock()
				if values["Priority"] != changed || !slices.Equal(f.api.Writes, want) {
					t.Errorf("settled priority changed: values = %v, writes = %v", values, f.api.Writes)
				}
				f.api.Mu.Unlock()
				assertPriorityRecord(t, f, draft.Key, "p1")
			}
		})
	}
}

// Rejects overriding any value observed before settlement, even an unlisted
// option, or confusing that observed value with the App's planned write.
func TestFilingLeavesExistingPriority(t *testing.T) {
	f := setup(t, 0)
	f.loadFields()
	draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	draft.Priority = "p1"
	f.api.Mu.Lock()
	f.api.AfterWrite = func(write string) {
		if write == "issue" {
			f.api.FieldValues[100]["Priority"] = "unlisted"
		}
	}
	f.api.Mu.Unlock()
	f.until(batch(draft), filed)
	f.api.Mu.Lock()
	if f.api.FieldValues[100]["Priority"] != "unlisted" || !slices.Equal(f.api.Writes, []string{"issue", "parent-100"}) {
		t.Errorf("priority changed: %v, writes = %v", f.api.FieldValues[100], f.api.Writes)
	}
	f.api.Mu.Unlock()
	assertPriorityRecord(t, f, draft.Key, "p1")
}

// Rejects recording a priority as settled before a read confirms it, and
// posting again when the create or field write landed before a lost checkpoint.
func TestFilingPriorityRecovery(t *testing.T) {
	for _, interrupted := range []string{"issue", "priority-100", "unobserved"} {
		t.Run(interrupted, func(t *testing.T) {
			f := setup(t, 0)
			f.loadFields()
			draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
			draft.Priority = "p1"
			b := batch(draft)
			f.api.Mu.Lock()
			f.api.DropPriority = true
			f.api.HidePriority = interrupted == "unobserved"
			f.api.Mu.Unlock()

			var restore func()
			if interrupted != "unobserved" {
				restore = f.failSaveAfter(interrupted, "filings")
			}
			result, _, err := f.filer.File(t.Context(), b)
			if err == nil || result.State == Filed {
				t.Fatalf("unsettled result = %+v, %v", result, err)
			}
			if restore != nil {
				if !strings.Contains(err.Error(), "lost save") {
					t.Fatal(err)
				}
				restore()
			} else {
				f.api.Mu.Lock()
				f.api.HidePriority = false
				f.api.Mu.Unlock()
				f.reopen(0)
			}
			result, _ = f.until(b, filed)
			f.api.Mu.Lock()
			want := []string{"issue", "parent-100", "priority-100"}
			if interrupted == "unobserved" {
				want = append(want, "priority-100")
			}
			if !slices.Equal(result.Issues, []int{100}) || !slices.Equal(f.api.Writes, want) ||
				f.api.FieldValues[100]["Priority"] != "p1" {
				t.Errorf("result = %+v, writes = %v, fields = %v", result, f.api.Writes, f.api.FieldValues[100])
			}
			f.api.Mu.Unlock()
			assertPriorityRecord(t, f, draft.Key, "p1")
		})
	}
}

// Rejects setting a draft priority on a matching open issue.
func TestFilingMatchedPriorityIsUntouched(t *testing.T) {
	f := setup(t, 0)
	draft := makeDraft(t, "gateway", "Gateway timeout", "HTTP requests stop after their deadline.")
	draft.Priority = "p1"
	f.seed(21, draft, 1, time.Time{})
	f.api.Mu.Lock()
	f.api.FieldValues[21] = map[string]string{"Priority": "p0"}
	f.api.Mu.Unlock()
	result, _ := f.until(batch(draft), filed)
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(result.Issues, []int{21}) || !slices.Equal(f.api.Writes, []string{"comment-21"}) ||
		f.api.FieldValues[21]["Priority"] != "p0" {
		t.Errorf("result = %+v, writes = %v, fields = %v", result, f.api.Writes, f.api.FieldValues[21])
	}
}

func assertPriorityRecord(t *testing.T, f *fixture, key, option string) {
	t.Helper()
	row, err := f.store.Get(t.Context(), controlplane.Key{Kind: controlplane.Filing, ID: "90"})
	if err != nil {
		t.Fatal(err)
	}
	var saved record
	if err := json.Unmarshal(row.Data, &saved); err != nil {
		t.Fatal(err)
	}
	rec := saved.Drafts[key]
	if row.Phase != string(Filed) || rec == nil || !rec.PrioritySettled || rec.Priority != option {
		t.Fatalf("settled record = %+v, phase = %s", rec, row.Phase)
	}
}
