package control

import (
	"context"
	"encoding/base64"
	"errors"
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
	if err := Init(context.Background(), f.s.cfg, f.s.gh); err != nil {
		f.t.Fatal(err)
	}
	f.reopenStore()
}

func (f *fixture) reopenStore() {
	f.t.Helper()
	store := newIssueStore(f.s.cfg.StateDir)
	if err := store.open(f.s.cfg.Repo); err != nil {
		f.t.Fatal(err)
	}
	f.s.store = store
}

func requireNext(t *testing.T, f *fixture, want actionKind) {
	t.Helper()
	if got := f.next(); got.kind != want {
		t.Fatalf("next = %v (%s), want %v", got.kind, got.reason, want)
	}
}

// A comment-backed fallback would replan, lose drafts, or treat a Kindling
// display whose marker was removed as a fix request.
func TestEditedDisplaysDoNotChangeWork(t *testing.T) {
	ctx := context.Background()
	t.Run("plan", func(t *testing.T) {
		f, h := newDesign(t, `{"status":"plan","plan":"Keep the saved plan.","question":""}`)
		f.s.cfg.Roles[config.RolePlanner] = f.s.cfg.Roles[config.RoleDesigner]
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

// Legacy payloads are fixtures in the old wire format. Import must preserve
// the records and original addresses even on unselected issues and old PRs.
func TestInitImportsLegacyDecisions(t *testing.T) {
	ctx := context.Background()
	t.Run("plan and moved sub-issue", func(t *testing.T) {
		f := newFixture(t, "kindling/skip")
		f.edit(func(st *ghState) {
			st.comment(7, "me", legacyMarker("ledger", `{"attempts":[{"role":"architect","outcome":"planned","started":"2026-12-03T20:00:00Z"}]}`))
			st.comment(7, "outsider", legacyMarker("ledger", `{}`))
			st.comment(7, "me", legacyMarker("plan", `{"started":"2026-12-03T20:00:00Z","text":"First plan."}`))
			st.comment(7, "me", legacyMarker("plan", `{"started":"2026-12-03T20:00:00Z","text":"Revised plan."}`))
		})
		f.initStore()
		requireNext(t, f, actImplement)
		o, err := f.s.observe(ctx, 7)
		if err != nil || o.plan == nil || o.plan.Text != "Revised plan." || o.ledger.Attempts[0].Role != "architect" {
			t.Fatalf("plan = %+v, ledger = %+v, err = %v", o.plan, o.ledger, err)
		}
		if err := f.s.publishPending(ctx, 7); err != nil || len(f.state().Writes) != 0 {
			t.Fatalf("import reposted a display: %v, writes %q", err, f.state().Writes)
		}

		f.subIssues(subIssue(9, "closed", "not_planned"))
		f.other(subIssue(12, "open", ""), 0)
		f.edit(func(st *ghState) { st.comment(9, "me", legacyMarker("closing", `{"moved":[12]}`)) })
		requireNext(t, f, actWait)
		f.other(subIssue(12, "closed", "completed"), 0)
		requireNext(t, f, actCloseParent)
	})

	t.Run("design drafts", func(t *testing.T) {
		f := newFiling(t, "kind/design")
		f.edit(func(st *ghState) {
			pr := &github.PR{Number: 70, State: "closed", Merged: true}
			pr.Head.Ref, pr.Head.SHA = branchName(7), "h1"
			st.PR = pr
			st.comment(7, "me", legacyMarker("ledger", `{"attempts":[{"role":"implementer","head":"h1","outcome":"done","started":"2026-12-03T20:00:00Z"}]}`))
			st.comment(7, "me", legacyMarker("drafts", `{"started":"2026-12-03T20:00:00Z","drafts":[{"key":"read-leases","title":"Read the lease file","kind":"task","body":"Read leases.\n\n**Done when:** leases can be read."}]}`))
		})
		f.initStore()
		requireNext(t, f, actFileDrafts)
		o, err := f.s.observe(ctx, 7)
		if err != nil || o.drafts == nil || len(o.drafts.Drafts) != 1 || o.drafts.Drafts[0].Key != "read-leases" {
			t.Fatalf("draft inputs = %+v, err = %v", o.drafts, err)
		}
		if err := f.s.publishPending(ctx, 7); err != nil || len(f.state().Writes) != 0 {
			t.Fatalf("import reposted a display: %v, writes %q", err, f.state().Writes)
		}
	})

	t.Run("reviews and request", func(t *testing.T) {
		f := newFixture(t)
		head := f.approvedPR(write(t, "kindling/main.go"))
		f.edit(func(st *ghState) {
			st.PR.Draft = false
			st.PR.Labels = []github.Label{{Name: labelMaintainerMerge}}
			older := *st.PR
			older.Number, older.State = 69, "closed"
			st.OlderPRs = []github.PR{older}
			st.comment(7, "me", legacyMarker("ledger", `{"attempts":[{"role":"implementer","outcome":"done","head":"`+head+`"}]}`))
			st.comment(69, "me", legacyMarker("review", `{"head":"old","verdict":"changes","summary":"Older PR."}`))
			st.comment(70, "me", legacyMarker("review", `{"head":"earlier","verdict":"changes","summary":"First round."}`))
			st.comment(70, "me", legacyMarker("review", `{"head":"`+head+`","verdict":"approve","summary":"Approved."}`))
			st.comment(70, "me", legacyMarker("ready", `{}`))
		})
		f.initStore()
		o, err := f.s.observe(ctx, 7)
		if err != nil || len(o.reviews) != 2 || o.reviews[0].Summary != "First round." || o.review.Summary != "Approved." {
			t.Fatalf("review rounds = %+v, err = %v", o.reviews, err)
		}
		older := f.document().PullRequests[69].Reviews
		c := f.state().Comments[69][0]
		if len(older) != 1 || older[0].Value.Summary != "Older PR." || older[0].Display.ID != c.ID ||
			older[0].Display.URL != c.HTMLURL || !older[0].Display.CreatedAt.Equal(c.CreatedAt) {
			t.Fatalf("older pull request review = %+v, want original review and address %+v", older, c)
		}
		requireNext(t, f, actWait)
		f.must()
		if len(f.state().Writes) != 0 {
			t.Fatalf("import reposted a display: %q", f.state().Writes)
		}
	})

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

func TestStoreStartupAndInterruptedImport(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.other(subIssue(8, "open", ""), 0)
	f.edit(func(st *ghState) {
		st.comment(7, "me", legacyMarker("ledger", `{"attempts":[{"cost":1}]}`))
		st.comment(8, "me", legacyMarker("ledger", `{"attempts":[{"cost":2}]}`))
		st.FailOn = "GET issues/8/comments"
	})
	path := f.s.store.manifestPath()
	if err := f.s.Run(ctx); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), path) {
		t.Fatalf("run with no manifest = %v", err)
	}
	if err := Init(ctx, f.s.cfg, f.s.gh); err == nil || !strings.Contains(err.Error(), "#8") {
		t.Fatalf("interrupted init = %v", err)
	}
	if _, err := os.Stat(f.s.store.issuePath(7)); err != nil {
		t.Fatalf("first issue was not written before interruption: %v", err)
	}
	if err := f.s.Run(ctx); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), path) {
		t.Fatalf("run after interrupted import = %v", err)
	}

	// Change the source for the first issue to detect reuse of any partial data.
	f.edit(func(st *ghState) { delete(st.Comments, 7) })
	f.initStore()
	if _, err := os.Stat(f.s.store.issuePath(7)); !os.IsNotExist(err) {
		t.Fatalf("partial document survived init: %v", err)
	}
	if d, err := f.s.store.load(8); err != nil || d.Ledger.totalSpend() != 2 {
		t.Fatalf("repeated import: ledger = %+v, err = %v", d.Ledger, err)
	}
	before, err := os.ReadFile(f.s.store.issuePath(8))
	if err != nil {
		t.Fatal(err)
	}
	if err := Init(ctx, f.s.cfg, f.s.gh); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("init with manifest = %v", err)
	}
	if after, err := os.ReadFile(f.s.store.issuePath(8)); err != nil || string(after) != string(before) {
		t.Fatalf("refused init changed a document, read error = %v", err)
	}

	if err := os.WriteFile(path, []byte(`{"repository":"other/repo","version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Run(ctx); err == nil || !strings.Contains(err.Error(), "other/repo") {
		t.Fatalf("run with wrong repository = %v", err)
	}
}

func TestInitAndRunShareStateLock(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	gh, err := github.New("o/r", fakeGitHub{
		file: f.file, origin: f.repo.origin,
		beforeRequest: func() error {
			err := f.s.Run(ctx)
			if err == nil || !strings.Contains(err.Error(), "kindling.lock") {
				t.Fatalf("run during init = %v, want lock refusal", err)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := Init(ctx, f.s.cfg, gh); err != nil {
		t.Fatal(err)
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
		!strings.Contains(posted.Body, "Total: $1200.00") || !strings.Contains(posted.Body, "<!-- kindling:ledger key:ledger -->") {
		t.Errorf("ledger display of %d bytes did not preserve the latest rows, total and key", len(posted.Body))
	}
}

func TestImportCompletesHoldFromStatement(t *testing.T) {
	f := newFixture(t, labelActionNeeded)
	f.edit(func(st *ghState) {
		st.comment(7, "me", legacyMarker("ledger", `{"attempts":[{"role":"implementer","outcome":"blocked","started":"2026-12-03T20:00:00Z"}]}`))
		st.comment(7, "me", legacyMarker("statement", `{"cause":"need","raised":"2026-12-03T20:00:00Z","summary":"An answer."}`))
	})
	f.initStore()
	f.must()
	attempts := f.ledger()
	if len(attempts) != 2 || attempts[1].Statement == nil || attempts[1].Statement.Summary != "An answer." ||
		attempts[1].Statement.URL != f.state().Comments[7][1].HTMLURL || len(f.statements()) != 1 {
		t.Fatalf("imported statement did not complete hold: %+v, writes %q", attempts, f.state().Writes)
	}
}
