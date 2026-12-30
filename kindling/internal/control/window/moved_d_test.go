package window

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// Reject missing settings decoding as zero or replacing the saved settings
// wholesale with defaults or the current configuration.
func TestWindowPendingAcrossSettingsUpgrade(t *testing.T) {
	h := &scripted{}
	f := judged(t, h)
	f.step("unclassified", 1)
	f.step("unclassified", 2)
	for i := range 2 {
		f.repo.Commit("main", map[string]string{"a.go": fmt.Sprintf("var a = %d\n", i), "b.go": fmt.Sprintf("var b = %d\n", i)}, "both crossing")
	}
	f.reserve()
	doc := f.doc()
	if doc.Pending == nil || len(doc.Pending.Selected) != 2 {
		t.Fatalf("expected both hot crossings, got %+v", doc.Pending)
	}
	want := doc.Settings
	want.RevisitPercent = 200
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(mustJSON(t, doc)), &raw); err != nil {
		t.Fatal(err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw["Settings"], &settings); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"DecisionFiles", "GainCount", "UnitPercent", "UnitGrowth", "GroupCount", "GroupOverlapPercent"} {
		delete(settings, key)
	}
	settings["RevisitPercent"] = json.RawMessage(mustJSON(t, want.RevisitPercent))
	raw["Settings"] = json.RawMessage(mustJSON(t, settings))
	f.store.data = []byte(mustJSON(t, raw))

	h.results = append(h.results, mustJSON(t, windowResult{Status: "done", SpreadAnswers: []roles.SpreadAnswer{windowAnswer(hotKey("a.go"), "leave"), windowAnswer(hotKey("b.go"), "leave")}}))
	f.pass()
	if len(h.Turns) != 1 {
		t.Fatalf("window launched %d specs, want 1", len(h.Turns))
	}
	doc = f.doc()
	if summary := doc.Summaries[doc.Cursor]; doc.Pending != nil || summary.Attempt == nil || summary.Attempt.Outcome != ledger.OutcomeStructured {
		t.Fatalf("upgraded window did not complete: pending %+v, attempt %+v", doc.Pending, summary.Attempt)
	}
	if doc.Settings != want {
		t.Fatalf("upgraded settings = %+v, want %+v", doc.Settings, want)
	}
}

// Reject following an absent format-8 key through a fresh file or choosing
// between two records that would translate along the same move chain.
func TestWindowUpgradeRetiresAbsentPaths(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			f := newFixture(t)
			f.configure(func(c *config.Config) { c.Spread.Stride = 3 })
			f.step("a.go", 1)
			f.repo.Run(f.repo.Origin, "rm", "a.go")
			files := map[string]string{"unclassified": "cursor\n"}
			if existing {
				files["x.go"] = "still present\n"
			}
			cursor := f.repo.Commit("main", files, "remove the old a.go")
			cfg := f.cfg
			stale := spread.Disposition{Issue: 91, Reason: "old path", Next: spread.Level{Count: 4, Denominator: 4}}
			live := spread.Disposition{Issue: 92, Reason: "live path"}
			if err := f.store.Edit(func(d *Document) {
				d.Cursor, d.Sequence = cursor, 4
				d.Settings, d.Paths = cfg.Spread, cfg.Architecture
				d.CheckLegacyPaths = true
				d.Dispositions = map[string]Tracked{ID(hotKey("a.go")): {Key: hotKey("a.go"), Disposition: stale}}
				if existing {
					d.Dispositions[ID(hotKey("x.go"))] = Tracked{Key: hotKey("x.go"), Disposition: live}
				}
			}); err != nil {
				t.Fatal(err)
			}
			f.add(github.Issue{Number: 92, Title: "Live issue"})
			if existing {
				f.repo.Run(f.repo.Origin, "mv", "x.go", "a.go")
				f.repo.Commit("main", nil, "move through vacant a.go")
			} else {
				f.step("a.go", 2)
			}
			f.repo.Run(f.repo.Origin, "mv", "a.go", "b.go")
			f.repo.Commit("main", nil, "move onward")
			end := f.step("b.go", 3)
			f.reserve()
			doc := f.doc()
			if doc.Cursor != end || doc.CheckLegacyPaths {
				t.Fatalf("advance did not settle the migration at %s: %+v", end, doc)
			}
			retired := hotKey("a.go")
			retired.PathHistory = string(spread.Retired) + ":" + cursor
			if d := doc.Dispositions[ID(retired)]; d.Disposition != stale {
				t.Fatalf("absent key's evidence was lost: %+v", d)
			}
			got := doc.Dispositions[ID(hotKey("b.go"))]
			if existing {
				if got.Disposition != live || doc.Pending != nil {
					t.Fatalf("live file lost its own disposition: %+v, pending %+v", got, doc.Pending)
				}
			} else if got.Issue != 0 || got.Reason != "" || doc.Pending == nil ||
				len(doc.Pending.Selected) != 1 || doc.Pending.Selected[0].Key != hotKey("b.go") {
				t.Fatalf("new file did not qualify afresh: %+v, pending %+v", got, doc.Pending)
			}
		})
	}
}
