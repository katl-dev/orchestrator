package control

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func legacyMarker(kind, payload string) string {
	return "<!-- kindling:" + kind + " " + base64.StdEncoding.EncodeToString([]byte(payload)) + " -->"
}

func (f *fixture) initStore() {
	f.t.Helper()
	f.reopenStore()
}

func (f *fixture) reopenStore() {
	f.t.Helper()
	f.s.store = newIssueStore(f.s.config().StateDir)
	lock, _, err := f.s.openStore()
	if err != nil {
		f.t.Fatal(err)
	}
	_ = lock.Close()
}

func requireNext(t *testing.T, f *fixture, want actionKind) {
	t.Helper()
	if got := f.next(); got.kind != want {
		t.Fatalf("next = %v (%s), want %v", got.kind, got.reason, want)
	}
}

// The risk mark must survive the planner result and reach the saved plan and
// its display. The harness schema limits marks to the supported categories.
func TestPlannerRecordsAndDisplaysRisk(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RolePlanner] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	h := &scriptedReviewer{results: []string{
		`{"status":"plan","plan":"Update the reader.","need":{},"risk":[{"category":"security","reason":"Input crosses the trust boundary. Ask @maintainer."}]}`,
	}}
	f.fakeDelivery(h)

	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.planJob(ctx, o); err != nil {
		t.Fatal(err)
	}
	want := []riskMark{{Category: "security", Reason: "Input crosses the trust boundary. Ask @maintainer."}}
	if p := f.document().latestPlan(); p == nil || !slices.Equal(p.Risk, want) {
		t.Fatalf("saved plan = %+v, want risk marks %+v", p, want)
	}
	if got := f.commentsOn(7, "Risk: `security`, Input crosses the trust boundary. Ask @\u200bmaintainer."); len(got) != 1 {
		t.Errorf("plan displays with the neutralised risk mark = %q, want one", got)
	}

	if len(h.specs) != 1 {
		t.Fatalf("planner ran %d times, want one", len(h.specs))
	}
	var schema struct {
		Required   []string
		Properties struct {
			Risk struct {
				Items struct {
					Properties struct {
						Category struct{ Enum []string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(h.specs[0].ResultSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if got := schema.Properties.Risk.Items.Properties.Category.Enum; !slices.Equal(got, []string{"boot", "disk", "update", "security", "trust"}) {
		t.Errorf("risk category enum = %q", got)
	}
	if !slices.Contains(schema.Required, "risk") {
		t.Error("planner result schema does not require risk")
	}
}

// A comment-backed fallback would replan, lose drafts, or treat a Kindling
// display whose marker was removed as a fix request.
func TestEditedDisplaysDoNotChangeWork(t *testing.T) {
	ctx := context.Background()
	t.Run("plan", func(t *testing.T) {
		f, h := newDesign(t, `{"status":"plan","plan":"Keep the saved plan.","need":{},"risk":[]}`)
		f.s.config().Roles[config.RolePlanner] = f.s.config().Roles[config.RoleDesigner]
		f.removeLabel("kind/design")
		f.initStore()
		o, err := f.s.observe(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.s.planJob(ctx, o); err != nil {
			t.Fatal(err)
		}
		requireNext(t, f, actImplement)
		f.edit(func(st *ghState) {
			st.Comments[7] = nil
			st.comment(7, "me", legacyMarker("plan", `{"text":"Replacement."}`))
		})
		f.reopenStore()

		requireNext(t, f, actImplement)
		o, err = f.s.observe(ctx, 7)
		if err != nil || o.plan == nil || o.plan.Text != "Keep the saved plan." || h.calls != 1 {
			t.Fatalf("plan after reopening = %+v, harness calls = %d, error = %v", o.plan, h.calls, err)
		}
		if err := f.s.appendAttempt(ctx, 7, impl(outcomeFailed, "", 1)); err != nil {
			t.Fatal(err)
		}
		if got := f.commentsOn(7, "<!-- kindling:ledger "); len(got) != 0 {
			t.Fatalf("deleted ledger display was recreated: %q", got)
		}
	})

	t.Run("drafts on a merged design", func(t *testing.T) {
		f := newFiling(t, "kind/design")
		f.initStore()
		a := designed(outcomeDone, "h1")
		a.Started = planStarted
		mergedDesign(f, a)
		d := leaseDraft()
		if err := f.s.recordDisplay(ctx, 7, func(doc *issueDocument) { doc.addAttemptDrafts(7, a, []draft{d}) }); err != nil {
			t.Fatal(err)
		}
		if got := f.commentsOn(7, "<!-- kindling:drafts key:"); len(got) != 1 || !strings.Contains(got[0], d.Body) {
			t.Fatalf("draft display does not contain the filing text: %q", got)
		}
		requireNext(t, f, actFileDrafts)
		f.edit(func(st *ghState) { st.Comments[7] = nil })
		f.reopenStore()
		requireNext(t, f, actFileDrafts)
		f.must()
		if created := f.created(); len(created) != 1 || created[0].Title != d.Title {
			t.Fatalf("created issues = %+v, want %q", created, d.Title)
		}
	})

	t.Run("review and merge request", func(t *testing.T) {
		f := newFixture(t)
		f.initStore()
		head := f.approvedPR(write(t, "kindling/main.go"))
		requireNext(t, f, actAskMerge)
		f.must()
		if err := f.s.recordReview(ctx, 7, 70, Review{Head: head, Verdict: outcomeApprove}); err != nil {
			t.Fatal(err)
		}
		requireNext(t, f, actWait)
		f.edit(func(st *ghState) {
			st.Comments[70] = slices.DeleteFunc(st.Comments[70], func(c github.Comment) bool {
				return strings.Contains(c.Body, "<!-- kindling:ready ")
			})
			st.Comments[70][len(st.Comments[70])-1].Body = "Please change this edited display."
		})
		f.reopenStore()
		requireNext(t, f, actWait)
		f.edit(func(st *ghState) { st.comment(70, "me", "Please rename it.") })
		requireNext(t, f, actImplement)
		o, err := f.s.observe(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		brief, err := f.s.implementBrief(ctx, o, f.next().fix)
		if err != nil || !strings.Contains(brief, "Please rename it.") || strings.Contains(brief, "edited display") {
			t.Errorf("brief = %q, err = %v", brief, err)
		}
	})
}

// Init imports no legacy comments: a ledger comment that is only a key leaves
// the issue without a document.
func TestInitIgnoresLegacyDecisions(t *testing.T) {
	t.Run("latest ledger is a key", func(t *testing.T) {
		f := newFixture(t)
		f.edit(func(st *ghState) {
			st.comment(7, "me", legacyMarker("ledger", `{"attempts":[{"role":"architect","outcome":"planned"}]}`))
			st.comment(7, "me", legacyMarker("plan", `{"text":"Do not import this."}`))
			st.comment(7, "me", "<!-- kindling:ledger key:ledger -->")
		})
		f.initStore()
		requireNext(t, f, actPlan)
		if _, err := os.Stat(f.s.store.issuePath(7)); !os.IsNotExist(err) {
			t.Fatalf("stat key-only ledger's document = %v, want no file", err)
		}
	})
}

// Rejects a run that refuses a missing store, clears the documents it finds
// while creating one, or rewrites an existing manifest.
func TestRunCreatesMissingStore(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	path := f.s.store.manifestPath()
	issuePath := f.s.store.issuePath(7)
	document := `{"ledger":{"attempts":[{"cost":1}]}}`
	if err := os.WriteFile(issuePath, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	// The fixture's GitHub has no repository, so run stops at its first request,
	// with the store ready.
	const stopped = "GET repos/o/r"
	if err := f.s.Run(ctx); err == nil || !strings.Contains(err.Error(), stopped) {
		t.Fatalf("run without a manifest = %v", err)
	}
	f.reopenStore()
	if after, err := os.ReadFile(issuePath); err != nil || string(after) != document {
		t.Fatalf("creating the store changed the document, read error = %v", err)
	}

	manifest, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Distinguish preserving the existing manifest from rewriting the same values.
	manifest = append(manifest, '\n')
	if err := os.WriteFile(path, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Run(ctx); err == nil || !strings.Contains(err.Error(), stopped) {
		t.Fatalf("run with a manifest = %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, manifest) {
		t.Fatalf("run changed the manifest, read error = %v", err)
	}

	if err := os.WriteFile(path, []byte(`{"repository":"other/repo","version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Run(ctx); err == nil || !strings.Contains(err.Error(), "other/repo") {
		t.Fatalf("run with wrong repository = %v", err)
	}
}

func TestRunHoldsStateLock(t *testing.T) {
	f := newFixture(t)
	lock, err := lockState(f.s.config().StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()

	if err := f.s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "kindling.lock") {
		t.Fatalf("run with the lock held = %v, want lock refusal", err)
	}
}

// A publisher that always creates when the address is absent duplicates the
// landed POST. A ledger that drops old records to fit the display loses spend.
func TestPendingDisplayRecoversLostPostAndKeepsFullLedger(t *testing.T) {
	f := newFixture(t)
	f.initStore()
	f.edit(func(st *ghState) { st.FailAt, st.Lost = 1, true })
	attempts := make([]Attempt, 1200)
	for i := range attempts {
		attempts[i] = Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Cost: 1}
	}
	attempts[0].Profile = "oldest"
	attempts[len(attempts)-1].Profile = "newest"
	err := f.s.editLedger(context.Background(), 7, func(l *Ledger) { l.Attempts = attempts })
	if err == nil {
		t.Fatal("lost POST response was not reported")
	}
	st := f.state()
	if len(st.Comments[7]) != 1 {
		t.Fatalf("comments after lost response = %+v", st.Comments[7])
	}
	posted := st.Comments[7][0]
	f.reopenStore()
	f.must()
	f.reopenStore()
	d := f.document()
	if f.writes("POST issues/7/comments") != 1 || d.LedgerDisplay.ID != posted.ID ||
		d.LedgerDisplay.URL != posted.HTMLURL || !d.LedgerDisplay.CreatedAt.Equal(posted.CreatedAt) {
		t.Fatalf("ledger display = %+v, writes %q, original ID %d", d.LedgerDisplay, f.state().Writes, posted.ID)
	}
	if len(d.Ledger.Attempts) != len(attempts) || d.Ledger.Attempts[0].Profile != "oldest" {
		t.Fatalf("reopened ledger lost old rows, count = %d", len(d.Ledger.Attempts))
	}
	if len(posted.Body) > 65536 || !utf8.ValidString(posted.Body) || strings.Contains(posted.Body, "oldest") ||
		!strings.Contains(posted.Body, "newest") || !strings.Contains(posted.Body, "Older rows omitted.") ||
		!strings.Contains(posted.Body, "Total recorded spend: $1200.00") || !strings.Contains(posted.Body, "<!-- kindling:ledger key:ledger -->") {
		t.Errorf("ledger display of %d bytes did not preserve the latest rows, total and key", len(posted.Body))
	}
}

func TestStoredStatementCompletesHold(t *testing.T) {
	f := newFixture(t, labelActionNeeded)
	f.initStore()
	st := Statement{Cause: causeStopped, Raised: planStarted, Summary: "An answer."}
	var posted github.Comment
	f.edit(func(state *ghState) {
		posted = state.comment(7, "me", legacyMarker("statement", `{"cause":"need","raised":"2026-12-03T20:00:00Z","summary":"An answer."}`))
	})
	d := display{Destination: 7, Marker: keyMarker(kindStatement, timeKey(st.Raised)), Body: st.Summary}
	d.setAddress(posted)
	f.seed(func(doc *issueDocument) {
		doc.Ledger.Attempts = []Attempt{{Role: config.RoleImplementer, Outcome: outcomeStopped, Started: st.Raised, Need: &Need{Kind: needPrerequisite, Summary: "An answer."}}}
		doc.Statements = []displayRecord[Statement]{{Value: st, Display: d}}
	})
	f.reopenStore()

	f.must()
	attempts := f.ledger()
	if len(attempts) != 2 || attempts[1].Outcome != outcomeEscalated ||
		attempts[1].Statement == nil || attempts[1].Statement.Summary != st.Summary ||
		attempts[1].Statement.URL != posted.HTMLURL || len(f.statements()) != 1 {
		t.Fatalf("stored statement did not complete hold: %+v, writes %q", attempts, f.state().Writes)
	}
}
