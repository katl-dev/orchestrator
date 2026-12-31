package publish_test

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// movedFileCompletions publishes the closing account and completion of issue 7.
type movedFileCompletions struct {
	t       *testing.T
	tracker githubtest.GitHub
	gh      *github.Client
	store   *store.Store
	p       *publish.Publisher
}

func newMovedFileCompletions(t *testing.T) *movedFileCompletions {
	t.Helper()
	tracker, gh := controltest.NewGitHub(t, &githubtest.State{Issue: github.Issue{Number: 7, State: "open"}})
	st := controltest.OpenStore(t, t.TempDir())
	return &movedFileCompletions{
		t:       t,
		tracker: tracker,
		gh:      gh,
		store:   st,
		p: &publish.Publisher{
			Store:         st,
			GitHub:        gh,
			Log:           slog.New(slog.DiscardHandler),
			Trusts:        func(login string) bool { return login == "me" },
			Repo:          func() string { return "o/r" },
			DefaultBranch: func() string { return "main" },
		},
	}
}

func (f *movedFileCompletions) record(attempts ...ledger.Attempt) {
	f.t.Helper()
	controltest.Record(f.t, f.store, 7, attempts...)
}

func (f *movedFileCompletions) doc() issue.Document {
	f.t.Helper()
	return controltest.Load(f.t, f.store, 7)
}

// account records body as a closing account posted before completions had keys.
func (f *movedFileCompletions) account(marker, body string, lostAddress bool) int64 {
	f.t.Helper()
	d := issue.Display{Destination: 7, Marker: marker, Body: body}
	var id int64
	f.tracker.Edit(func(st *githubtest.State) {
		posted := st.AddComment(7, "me", d.Text())
		id = posted.ID
		if lostAddress {
			d.Pending = true
		} else {
			d.SetAddress(posted)
		}
	})
	controltest.Edit(f.t, f.store, 7, func(doc *issue.Document) { doc.Closing = &d })
	return id
}

func (f *movedFileCompletions) setState(state, reason string) {
	f.tracker.Edit(func(st *githubtest.State) { st.SetIssueState(7, state, reason) })
}

// recover settles what the document records against what GitHub shows, as a
// pass does before it reads the issue.
func (f *movedFileCompletions) recover() error {
	f.t.Helper()
	v, err := f.gh.Observe(f.t.Context(), 7, issue.BranchName(7))
	if err != nil {
		return err
	}
	doc := f.doc()
	return f.p.Recover(f.t.Context(), v, &doc)
}

func (f *movedFileCompletions) mustRecover() {
	f.t.Helper()
	if err := f.recover(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *movedFileCompletions) accounts() []string {
	return f.tracker.CommentsOn(7, issue.MarkerPrefix(issue.KindClosing))
}

func (f *movedFileCompletions) close(body string, c ledger.Completion) error {
	f.t.Helper()
	if err := f.p.Closing(f.t.Context(), 7, body, nil, &c); err != nil {
		return err
	}
	return f.p.CloseCompleted(f.t.Context(), 7)
}

func movedFileMet() ledger.Attempt {
	return ledger.Attempt{
		Role:    config.RolePlanner,
		Outcome: ledger.OutcomeMet,
		Started: time.Now(),
		Met:     &ledger.MetEvidence{Account: "The default branch already reports retries.", Refs: []string{"a.txt"}},
	}
}

func movedFileLegacyMarker() string {
	m, _ := issue.EncodeMarker(issue.KindClosing, issue.Closing{})
	return m
}

// movedFileLegacy records the ledger of a legacy completion of the kind and
// returns the account that announced it and the completion it stands for.
func movedFileLegacy(f *movedFileCompletions, kind string) (marker, body string, c ledger.Completion) {
	f.t.Helper()
	marker = movedFileLegacyMarker()
	switch kind {
	case "merge":
		return marker, "The pull request merged in #70 and creates no issues.", ledger.Completion{PR: 70}
	case "met":
		a := movedFileMet()
		f.record(a)
		return marker, publish.MetClosingBody(&a), ledger.Completion{Decision: a.Started}
	case "obsolete":
		a := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageClose}, decidetest.WithStarted(time.Now()))
		f.record(a)
		controltest.Edit(f.t, f.store, 7, func(d *issue.Document) { d.MovedRequirements = &issue.Closing{Moved: []int{30}} })
		return issue.KeyMarker(issue.KindClosing, "obsolete"), "**Closing as not planned.**\n\nThe requirements go elsewhere.", ledger.Completion{Decision: a.Started}
	}
	f.t.Fatalf("unknown legacy account %q", kind)
	return "", "", ledger.Completion{}
}

// A report link supplied by a model cannot be promoted to a completion.
// The spike's actual report line follows the entire investigation summary.
func TestLegacyCompletionIgnoresReportLinksInProse(t *testing.T) {
	for _, name := range []string{"met", "obsolete", "spike"} {
		t.Run(name, func(t *testing.T) {
			const prose = "[Report](https://github.com/o/r/blob/main/docs/spikes/7-report.md) merged in #9000."
			f := newMovedFileCompletions(t)
			var marker, body string
			var c ledger.Completion
			switch name {
			case "spike":
				a := decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead("h1"), decidetest.WithStarted(time.Now()),
					decidetest.WithDetail("Read the old report.\n\n"+prose))
				a.Answer, a.Report = "answered", "docs/spikes/7-report.md"
				f.record(a)
				f.tracker.Edit(func(st *githubtest.State) {
					pr := &github.PR{Number: 70, State: "closed", Merged: true}
					pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), "h1"
					st.PR = pr
				})
				marker, c = movedFileLegacyMarker(), ledger.Completion{PR: 70}
				body = fmt.Sprintf("**Investigation answered.** %s\n\n[Report](https://github.com/o/r/blob/main/%s) merged in #70.\n", a.Detail, a.Report)
			default:
				marker, body, c = movedFileLegacy(f, name)
				body += "\n\n" + prose
				if name == "met" {
					a := f.doc().Ledger.Attempts[0]
					a.Met.Account += "\n\n" + prose
					f.record(a)
					body = publish.MetClosingBody(&a)
				}
			}
			f.account(marker, body, false)
			f.setState("closed", "completed")

			f.mustRecover()

			if l := f.doc().Ledger; !l.HasCompletion(c) || l.CompletedPR(9000) {
				t.Fatalf("legacy account recorded the wrong completion: %+v", l.Attempts)
			}
		})
	}
}

// Recovery of an unlanded legacy close must reuse the published comment,
// including a POST whose address was lost just before upgrading.
func TestLegacyClosingPublicationReusesComment(t *testing.T) {
	for _, kind := range []string{"merge", "met", "obsolete"} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lost-address-%t", kind, lost), func(t *testing.T) {
				f := newMovedFileCompletions(t)
				marker, body, c := movedFileLegacy(f, kind)
				id := f.account(marker, body, lost)

				f.mustRecover()
				if err := f.close(body, c); err != nil {
					t.Fatal(err)
				}

				accounts, doc := f.accounts(), f.doc()
				if f.tracker.State().Issue.State != "closed" || !doc.Ledger.HasCompletion(c) || len(accounts) != 1 ||
					doc.Closing.ID != id || !strings.Contains(accounts[0], issue.KeyMarker(issue.KindClosing, c.Key())) {
					t.Fatalf("legacy close did not reuse its comment: %q, writes %v", accounts, f.tracker.State().Writes)
				}
			})
		}
	}
}

// A failed close records no completion. A lost response must settle, also when
// a maintainer already reopened the issue.
func TestRecoverIssueCompletionAfterCloseFailure(t *testing.T) {
	for _, name := range []string{"failed close", "lost response", "lost response and reopened"} {
		t.Run(name, func(t *testing.T) {
			f := newMovedFileCompletions(t)
			a := movedFileMet()
			f.record(a)
			c := ledger.Completion{Decision: a.Started}
			f.tracker.Edit(func(st *githubtest.State) { st.FailOn, st.Lost = "close issues/7", name != "failed close" })
			if err := f.close(publish.MetClosingBody(&a), c); err == nil {
				t.Fatal("injected close failure passed")
			}
			if d := f.doc(); d.Completing == nil || d.Ledger.HasCompletion(c) {
				t.Fatalf("failed request did not leave a pending close: %+v", d.Completing)
			}
			if name == "lost response and reopened" {
				f.setState("open", "reopened")
			}

			f.mustRecover()

			d := f.doc()
			landed := name != "failed close"
			if d.Completing != nil || d.Ledger.HasCompletion(c) != landed {
				t.Fatalf("after recovery: completion %t, pending %+v", d.Ledger.HasCompletion(c), d.Completing)
			}
			if f.tracker.WriteCount("PATCH issues/7") != 1 {
				t.Fatalf("recovery repeated the close: %v", f.tracker.State().Writes)
			}
		})
	}
}

// A failed event read cannot stage a close or settle a lost response. The
// intent is kept until the reopen count is available again.
func TestIssueCompletionRequiresReopenEvents(t *testing.T) {
	f := newMovedFileCompletions(t)
	a := movedFileMet()
	f.record(a)
	c := ledger.Completion{Decision: a.Started}
	body := publish.MetClosingBody(&a)
	f.tracker.Edit(func(st *githubtest.State) { st.FailOn = "GET issues/7/events" })
	if err := f.close(body, c); err == nil || f.doc().Completing != nil || len(f.accounts()) != 0 {
		t.Fatal("staged a close without reading the reopen count")
	}
	f.tracker.Edit(func(st *githubtest.State) { st.FailOn, st.Lost = "close issues/7", true })
	if err := f.close(body, c); err == nil || f.tracker.State().Issue.State != "closed" {
		t.Fatal("close did not land with a lost response")
	}
	f.setState("open", "reopened")

	f.tracker.Edit(func(st *githubtest.State) { st.FailOn = "GET issues/7/events" })
	if err := f.recover(); err == nil || f.doc().Completing == nil || f.doc().Ledger.HasCompletion(c) {
		t.Fatal("recovery advanced without reading the reopen count")
	}
	f.mustRecover()
	if d := f.doc(); d.Completing != nil || !d.Ledger.HasCompletion(c) {
		t.Fatalf("lost close did not settle: %+v", d.Completing)
	}
}

// An old closing account still establishes completion when a reopen event
// proves the issue was closed before the first pass with the new store format.
func TestLegacyIssueCompletionSurvivesReopen(t *testing.T) {
	for _, name := range []string{"merge", "obsolete", "met"} {
		t.Run(name, func(t *testing.T) {
			f := newMovedFileCompletions(t)
			marker, body, c := movedFileLegacy(f, name)
			f.account(marker, body, false)
			f.setState("closed", "completed")
			f.setState("open", "reopened")

			f.mustRecover()
			f.mustRecover()

			if f.tracker.WriteCount("PATCH issues/7") != 0 || !f.doc().Ledger.HasCompletion(c) {
				t.Fatalf("legacy completion did not settle: %+v, writes %v", f.doc().Ledger.Attempts, f.tracker.State().Writes)
			}
		})
	}
}

// A legacy met comment still in the display slot cannot stand for a later
// decision, even if both attempts reported the same evidence.
func TestLegacyClosedMetAccountDoesNotCompleteLaterDecision(t *testing.T) {
	f := newMovedFileCompletions(t)
	prior := movedFileMet()
	prior.Started = prior.Started.Add(-time.Minute)
	prior.Met.Closed = true
	f.record(prior)
	body := publish.MetClosingBody(&prior)
	f.account(movedFileLegacyMarker(), body, false)
	f.setState("closed", "completed")
	f.setState("open", "reopened")
	next := movedFileMet()
	f.record(prior, next)
	c := ledger.Completion{Decision: next.Started}

	f.mustRecover()
	if f.doc().Ledger.HasCompletion(c) {
		t.Fatal("the earlier account completed the later decision")
	}
	if err := f.close(publish.MetClosingBody(&next), c); err != nil {
		t.Fatal(err)
	}
	if len(f.accounts()) != 2 || !f.doc().Ledger.HasCompletion(c) {
		t.Fatalf("later decision did not close independently: %q", f.accounts())
	}
}
