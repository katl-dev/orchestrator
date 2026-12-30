package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/roles"
)

const note = "_Opened by a test._"

// newFiling is a fixture for filing from issue 7, which has an ID so that
// issues can be linked to it.
func newFiling(t *testing.T, labels ...string) *fixture {
	t.Helper()
	return setupFiling(newFixture(t, labels...))
}

func newSerialFiling(t *testing.T, labels ...string) *fixture {
	t.Helper()
	return setupFiling(newSerialFixture(t, labels...))
}

func setupFiling(f *fixture) *fixture {
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Issues = config.Issues{Labels: []string{"kindling"}, DesignLabel: "kind/design", SpikeLabel: "kind/spike"}
	f.edit(func(st *githubtest.State) { st.Issue.ID = 7000 })
	return f
}

// add puts an issue into the tracker, authored by kindling and open unless it
// says otherwise.
func (f *fixture) add(i github.Issue) {
	f.t.Helper()
	f.edit(func(st *githubtest.State) { st.Add(i) })
}

func (f *fixture) addEpic(n int) {
	f.add(github.Issue{Number: n, Title: fmt.Sprintf("Epic %d about unrelated things", n), Body: "Group of work number " + strconv.Itoa(n), Type: &github.IssueType{Name: issue.TypeEpic}})
}

// fileDrafts files drafts from issue 7.
func (f *fixture) fileDrafts(drafts ...issue.Draft) ([]filing.Standing, error) {
	return f.s.filer.File(context.Background(), 7, 7, note, drafts)
}

func (f *fixture) mustFile(drafts ...issue.Draft) []filing.Standing {
	f.t.Helper()
	got, err := f.fileDrafts(drafts...)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

// created returns the issues a test opened, by number.
func (f *fixture) created() []github.Issue {
	var found []github.Issue
	for _, i := range f.state().All() {
		if i.Number >= 100 {
			found = append(found, i)
		}
	}
	return found
}

func (f *fixture) writes(route string) int {
	n := 0
	for _, w := range f.state().Writes {
		if w == route {
			n++
		}
	}
	return n
}

// commentsOn returns the comments on issue n that hold text.
func (f *fixture) commentsOn(n int, text string) []string {
	var found []string
	for _, c := range f.state().Comments[n] {
		if strings.Contains(c.Body, text) {
			found = append(found, c.Body)
		}
	}
	return found
}

func isRefusal(err error) bool {
	var r filing.Refusal
	return errors.As(err, &r)
}

func (f *fixture) parentOf(n int) int { return f.s.gh.ParentOf(f.state().View(n)) }

func newMergedReviewFiling(t *testing.T, r issue.Review) *fixture {
	t.Helper()
	f := newFiling(t)
	f.edit(func(st *githubtest.State) {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), r.Head
		st.PR = pr
	})
	f.record(decidetest.Implemented(r.Head, 1))
	f.seedReview(r)
	return f
}

func (f *fixture) filedReviewFollowUp(number int) issue.FiledReviewFollowUp {
	f.t.Helper()
	doc, err := f.s.store.Load(number)
	if err != nil || len(doc.FiledReviewFollowUps) != 1 {
		f.t.Fatalf("issue %d has review follow-ups %+v, want exactly one: %v", number, doc.FiledReviewFollowUps, err)
	}
	return doc.FiledReviewFollowUps[0]
}

// Reject re-creating a matched draft after intake loses the match, crediting
// a previously filed issue without creation evidence, or using edited text
// as the original revision after an interrupted create.
func TestMergedReviewFilingRecoversProvenance(t *testing.T) {
	for _, mode := range []string{"lost create", "unverified placement", "edited title", "edited body", "edited match", "pre-existing origin"} {
		t.Run(mode, func(t *testing.T) {
			finding, check := trialReviewFinding()
			r := storedReview(t, []templateFinding{finding}, []templateCheck{check}, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			f := newMergedReviewFiling(t, r)
			d := *r.Findings[0].Draft
			number, wantCreates, exclusion := 100, 1, ""
			switch mode {
			case "lost create", "edited title", "edited body":
				f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues", true })
			case "unverified placement":
				f.addEpic(40)
				f.edit(func(st *githubtest.State) { st.Parent, st.HideParent = 40, 40 })
			case "edited match":
				number, wantCreates, exclusion = 50, 0, "matched-issue"
				f.add(github.Issue{Number: number, Title: d.Title, Body: d.Body})
				f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues/50/comments", true })
			case "pre-existing origin":
				number, wantCreates, exclusion = 50, 0, "unverified-creation"
				title, body, err := filing.DraftText(70, note, d)
				if err != nil {
					t.Fatal(err)
				}
				f.add(github.Issue{Number: number, Title: title, Body: body})
			}

			if mode != "pre-existing origin" {
				if err := f.reconcile(); err == nil || f.state().Issue.State != "open" {
					t.Fatalf("expected an interrupted filing: %v, writes %v", err, f.state().Writes)
				}
				if mode != "edited match" {
					i := f.state().View(number)
					mark, err := issue.OriginOf(i, f.s.id.trusts)
					if err != nil || mark == nil {
						t.Fatalf("expected the created issue to survive: %v, writes %v", err, f.state().Writes)
					}
					if claimed, err := f.s.store.ClaimEpic(number, mark.For, mark.DraftKey()); err != nil || claimed {
						t.Fatalf("created issue was released before filing completed: claim %t, %v", claimed, err)
					}
				}
			}
			original := f.state().View(number)
			f.reopenStore()
			f.edit(func(st *githubtest.State) {
				st.HideParent = 0
				st.Update(number, func(i *github.Issue) {
					if mode == "edited match" || mode == "edited title" {
						i.Title = "Rotate transport logs"
					}
					if mode == "edited match" || mode == "edited body" {
						i.Body = strings.Replace(i.Body, issue.StripMarkers(original.Body), "Rotate logs weekly.", 1)
					}
				})
			})
			if mode == "edited title" || mode == "edited body" {
				exclusion = "changed-revision"
			}
			f.must()
			f.reopenStore()
			f.must()
			if f.writes("POST issues") != wantCreates || f.state().Issue.State != "closed" {
				t.Fatalf("filing did not close using the original issue: %v", f.state().Writes)
			}
			if mode == "edited match" && len(f.commentsOn(number, issue.MarkerPrefix(issue.KindDraft))) != 1 {
				t.Fatal("the original match should get one comment")
			}
			got := f.filedReviewFollowUp(number)
			if got.SourcePR != 70 || got.Key != d.Key || got.Origin.At != finding.At || got.Exclusion != exclusion ||
				got.Revision != filing.Revision(original.Title, original.Body) {
				t.Fatalf("recovered provenance = %+v, want original revision and exclusion %q", got, exclusion)
			}
		})
	}
}

// Reject carrying a failed create's revision or another origin's filing into a
// new create, which would exclude the issue despite its intact review text.
func TestMergedReviewFilingReplacesStaleProvenance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retry   bool
		matched int
	}{
		{name: "failed create with changed note", retry: true},
		{name: "intent from another origin"},
		{name: "match from another origin", matched: 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finding, check := trialReviewFinding()
			r := storedReview(t, []templateFinding{finding}, []templateCheck{check}, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			f := newMergedReviewFiling(t, r)
			d := *r.Findings[0].Draft
			key := d.FilingKey()
			origin := issue.ReviewFollowUpOrigin{Head: r.Head, Round: 1, Finding: 1, At: finding.At}
			if tc.retry {
				now := time.Now()
				closed := now.Add(-24 * time.Hour)
				f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, State: "closed", ClosedAt: &closed})
				f.edit(func(st *githubtest.State) { st.FailOn = "POST issues" })
				if err := f.reconcile(); err == nil || len(f.created()) != 0 || f.state().Issue.State != "open" {
					t.Fatalf("expected a failed create with no new issue: %v, writes %v", err, f.state().Writes)
				}
				intent, ok := f.document().ReviewFilings[70][key]
				if !ok || intent.Matched != 0 || !intent.Origin.Equal(origin) || intent.Revision.Body == "" {
					t.Fatalf("expected a stored create intent, got %+v", intent)
				}
				f.reopenStore()
				older := now.Add(-31 * 24 * time.Hour)
				f.edit(func(st *githubtest.State) {
					st.Update(50, func(i *github.Issue) { i.ClosedAt = &older })
				})
			} else {
				stale := origin
				stale.Head = "earlier-head"
				if err := f.s.store.Edit(7, func(d *issue.Document) {
					if d.ReviewFilings == nil {
						d.ReviewFilings = map[int]map[string]issue.ReviewFiling{}
					}
					if d.ReviewFilings[70] == nil {
						d.ReviewFilings[70] = map[string]issue.ReviewFiling{}
					}
					d.ReviewFilings[70][key] = issue.ReviewFiling{
						Origin: stale, Matched: tc.matched, Revision: filing.Revision("Earlier title", "Earlier body"),
					}
				}); err != nil {
					t.Fatal(err)
				}
			}

			f.must()
			filed := f.created()
			if len(filed) != 1 || f.state().Issue.State != "closed" {
				t.Fatalf("expected one created issue and a closed source, writes %v", f.state().Writes)
			}
			if tc.retry && strings.Contains(filed[0].Body, "This resembles #50") {
				t.Errorf("filed body mentions the expired lookalike: %q", filed[0].Body)
			}
			got := f.filedReviewFollowUp(filed[0].Number)
			wantRevision := filing.Revision(filed[0].Title, filed[0].Body)
			if got.SourcePR != 70 || got.Key != key || !got.Origin.Equal(origin) || got.Exclusion != "" || got.Revision != wantRevision {
				t.Fatalf("filed provenance = %+v, want origin %+v, revision %+v and no exclusion", got, origin, wantRevision)
			}
		})
	}
}

// Reject trusting a stale listing or a binding in Filed, keeping the old pin
// through a new match or an interrupted create, and letting a comment on a
// deleted match prevent filing from checking the pin.
func TestMergedReviewFilingReplacesClosedMatch(t *testing.T) {
	for _, mode := range []string{"lost create", "saved standing only", "another match", "deleted match"} {
		t.Run(mode, func(t *testing.T) {
			finding, check := trialReviewFinding()
			r := storedReview(t, []templateFinding{finding}, []templateCheck{check}, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			f := newMergedReviewFiling(t, r)
			d := *r.Findings[0].Draft
			f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body})
			failOn, reason := "POST issues/50/comments", "not_planned"
			if mode == "saved standing only" {
				failOn, reason = "POST issues/7/comments", "completed"
			}
			f.edit(func(st *githubtest.State) { st.FailOn = failOn })
			if err := f.reconcile(); err == nil || f.state().Issue.State != "open" || f.state().FailOn != "" {
				t.Fatalf("expected filing to stop at %s: %v, writes %v", failOn, err, f.state().Writes)
			}
			if mode == "saved standing only" {
				if got := f.document().Filed[70][d.Key]; got != 50 {
					t.Fatalf("original standing = #%d, want #50", got)
				}
				f.seed(func(doc *issue.Document) { delete(doc.ReviewFilings[70], d.Key) })
			}
			f.edit(func(st *githubtest.State) {
				if mode == "deleted match" {
					delete(st.Others, 50)
					st.DeletedIssue = 50
					return
				}
				st.SetIssueState(50, "closed", reason)
				now := time.Now()
				st.Update(50, func(i *github.Issue) { i.ClosedAt = &now })
				st.ListedOpen = map[int]bool{50: true}
			})

			number, wantCreates, exclusion := 100, 1, ""
			switch mode {
			case "lost create":
				f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues", true })
				if err := f.reconcile(); err == nil || f.state().Issue.State != "open" || f.writes("POST issues") != 1 {
					t.Fatalf("expected an interrupted create: %v, writes %v", err, f.state().Writes)
				}
				if body := f.state().View(number).Body; strings.Count(body, "This resembles #50") != 1 {
					t.Fatalf("new issue should mention the recently closed match once: %q", body)
				}
				f.reopenStore()
				f.edit(func(st *githubtest.State) {
					st.SetIssueState(50, "open", "")
					st.Update(50, func(i *github.Issue) { i.ClosedAt = nil })
				})
			case "another match":
				number, wantCreates, exclusion = 51, 0, "matched-issue"
				f.add(github.Issue{Number: number, Title: d.Title, Body: d.Body})
			}
			f.must()
			if mode == "deleted match" {
				f.reopenStore()
				f.must()
				if f.writes(failOn) != 1 {
					t.Errorf("duplicate comment was retried after its destination disappeared: %v", f.state().Writes)
				}
			}
			if f.writes("POST issues") != wantCreates || f.state().Issue.State != "closed" {
				t.Fatalf("filing did not complete with %d creates: %v", wantCreates, f.state().Writes)
			}
			closing := f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))
			isMatch := mode == "another match"
			if len(closing) != 1 || !strings.Contains(closing[0], fmt.Sprintf("- #%d ", number)) ||
				strings.Contains(closing[0], "an existing issue stands") != isMatch {
				t.Fatalf("closing comment should name #%d (matched %t): %q", number, isMatch, closing)
			}
			doc := f.document()
			if got := doc.Filed[70][d.Key]; got != number {
				t.Errorf("standing = #%d, want #%d", got, number)
			}
			if isMatch && doc.ReviewFilings[70][d.Key].Matched != number {
				t.Errorf("replayed filing did not pin #%d: %+v", number, doc.ReviewFilings[70][d.Key])
			}
			ghIssue := f.state().View(number)
			got := f.filedReviewFollowUp(number)
			if got.Exclusion != exclusion || got.Revision != filing.Revision(ghIssue.Title, ghIssue.Body) {
				t.Errorf("recovered provenance = %+v, want the issue's revision and exclusion %q", got, exclusion)
			}
		})
	}
}

func (f *fixture) triaged(started time.Time, action, title, body string) ledger.Attempt {
	return decidetest.TriageRow(ledger.Triage{Action: action, Title: title, Body: body, Reason: "needs it"}, decidetest.WithStarted(started))
}

var triageStart = time.Date(2026, 12, 5, 1, 2, 3, 456789000, time.UTC)

// Triage filed with a marker that has no key. A replay of the same triage entry
// finds that issue, though it is closed: an implementation that ignores markers
// from before keys files it again.
func TestTriageReplayFindsAnOldFiling(t *testing.T) {
	f := newFiling(t)
	old, err := issue.EncodeMarker(issue.KindOrigin, struct {
		For     int       `json:"for"`
		Started time.Time `json:"started"`
	}{7, triageStart})
	if err != nil {
		t.Fatal(err)
	}
	d := filingtest.LeaseDraft()
	f.add(github.Issue{Number: 60, Title: d.Title, Body: d.Body + "\n\n" + old, State: "closed"})
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))

	f.must()

	st := f.state()
	assertNoStatements(t, f)
	assertNotHeld(t, f)
	if f.writes("POST issues") != 0 || len(st.Edges[7]) != 0 {
		t.Errorf("writes %q, statements %q, labels %q", st.Writes, f.statements(), f.labels())
	}
	if next := f.next(); next.Kind != decide.ActTriage || !strings.Contains(next.Reason, "#60") || !strings.Contains(next.Reason, "closed") {
		t.Errorf("next = %s, %q, want triage with the refusal", next.Kind, next.Reason)
	}
}

// An accepted write is not a link or a parent, so the batch is not reported as
// filed, and triage records nothing.
func TestReportedOnlyAfterReadBack(t *testing.T) {
	t.Run("links", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 40, Title: "Forty", Body: "Waits"})
		f.edit(func(st *githubtest.State) { st.HideEdges = 40 })
		d := filingtest.LeaseDraft()
		d.Blocks = []int{40}
		_, err := f.fileDrafts(d)
		if err == nil || isRefusal(err) || len(f.state().Hidden[40]) != 1 {
			t.Errorf("err = %v, hidden %v", err, f.state().Hidden)
		}
	})
	t.Run("parents", func(t *testing.T) {
		f := newFiling(t)
		f.addEpic(30)
		f.edit(func(st *githubtest.State) { st.Parent, st.HideParent = 30, 30 })
		_, err := f.fileDrafts(filingtest.LeaseDraft())
		if err == nil || isRefusal(err) || f.writes("POST issues/30/sub_issues") != 1 {
			t.Errorf("err = %v, writes %q", err, f.state().Writes)
		}
	})
	t.Run("triage", func(t *testing.T) {
		f := newFiling(t)
		f.edit(func(st *githubtest.State) { st.HideEdges = 7 })
		d := filingtest.LeaseDraft()
		f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))
		if err := f.reconcile(); err == nil {
			t.Fatal("reconcile reported the filing")
		}
		if slices.Contains(strings.Fields(f.outcomes()), ledger.OutcomeDeferred) || len(f.state().Edges[7]) != 0 {
			t.Errorf("ledger %q, edges %v", f.outcomes(), f.state().Edges)
		}
	})
}

// Checking only direct blockers would link 7 to 40 and close the cycle.
func TestTriageRefusesCycle(t *testing.T) {
	f := newFiling(t)
	d := filingtest.LeaseDraft()
	f.add(github.Issue{Number: 40, Title: d.Title, Body: d.Body})
	f.add(github.Issue{Number: 41, Title: "Forty-one", Body: "Between"})
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{40: {41}, 41: {7}} })
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))

	f.must()

	st := f.state()
	assertNotHeld(t, f)
	assertNoStatements(t, f)
	if len(st.Edges[7]) != 0 {
		t.Errorf("edges %v, labels %q, statements %q", st.Edges, f.labels(), f.statements())
	}
	if next := f.next(); next.Kind != decide.ActTriage || !strings.Contains(next.Reason, "cycle") {
		t.Errorf("next = %s, %q, want triage with the cycle", next.Kind, next.Reason)
	}
	if f.writes("POST issues") != 0 {
		t.Errorf("writes %q", st.Writes)
	}
}

// Triage opens its blocker through the operation: an implementation that still
// opens it itself has no key, no parent and no duplicate check.
func TestTriageFilesThroughTheOperation(t *testing.T) {
	f := newFiling(t, "area/x")
	f.addEpic(30)
	f.edit(func(st *githubtest.State) { st.Parent = 30 })
	d := filingtest.LeaseDraft()
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))

	f.must()

	made := f.created()
	if len(made) != 1 {
		t.Fatalf("%d issues filed", len(made))
	}
	o, err := issue.OriginOf(made[0], f.s.id.trusts)
	if err != nil || o == nil || o.For != 7 || o.DraftKey() != fmt.Sprintf("triage-%d", triageStart.UnixNano()) {
		t.Errorf("origin %+v, %v", o, err)
	}
	i := f.state().View(made[0].Number)
	if !i.HasLabel(issue.LabelTask) || !i.HasLabel("area/x") || f.parentOf(i.Number) != 30 || !slices.Equal(f.state().Edges[7], []int{i.Number}) {
		t.Errorf("labels %v, parent %d, edges %v", i.Labels, f.parentOf(i.Number), f.state().Edges)
	}

	// A second triage that asks for the same work is a duplicate of the issue.
	f.record(append(f.ledger(), f.triaged(triageStart.Add(time.Hour), ledger.TriageTask, d.Title, d.Body))...)
	f.must()

	if len(f.created()) != 1 || !slices.Equal(f.state().Edges[7], []int{made[0].Number}) {
		t.Errorf("issues filed %d, edges %v, writes %q", len(f.created()), f.state().Edges, f.state().Writes)
	}
}

// A lost dependency-write response leaves the newly filed blocker excluded
// from selection. Its home must remain runnable to finish the filing.
func TestTriageFilingResumesThroughResync(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(30)
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 30
		st.FailOn, st.Lost = postPrerequisite, true
		st.ListGraph = true
	})
	d := filingtest.LeaseDraft()
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))
	if err := f.reconcile(); err == nil || !slices.Equal(f.state().Edges[7], []int{100}) {
		t.Fatalf("expected a lost dependency write: %v, edges %v", err, f.state().Edges)
	}
	f.reopenStore()
	f.s.resetScheduler()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if selected[100] || !f.s.queued(7) {
		t.Fatalf("unverified blocker selected or home idle: %v", selected)
	}
	f.must()
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || len(f.created()) != 1 {
		t.Fatalf("replay did not schedule the verified blocker: %v", selected)
	}
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending {
		t.Fatalf("destination reservation after replay = %t, %v", pending, err)
	}
}

// Reject keeping an abandoned triage registration after its home closes.
// The draft must become schedulable and the destination epic closable.
func TestResyncReleasesClosedHomeFiling(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(30)
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 30
		st.SubIssues = map[int][]github.Issue{30: {st.Issue}}
		st.FailOn = postPrerequisite
		st.ListGraph = true
	})
	d := filingtest.LeaseDraft()
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 30 {
		t.Fatalf("expected interrupted filing after placement: %v, writes %v", err, f.state().Writes)
	}
	ctx := context.Background()
	f.s.resync(ctx)
	o, err := f.s.reader.Read(ctx, 30)
	selected := f.selection()
	if err != nil || decide.Parent(o.Facts).Reason != "parent: waiting for filing to finish" || selected[100] {
		t.Fatalf("interrupted filing not reserved: %v, %v, selection %v", decide.Parent(o.Facts), err, selected)
	}
	f.edit(func(st *githubtest.State) { st.Issue.State = "closed" })
	f.reopenStore()
	// Reject releasing an abandoned home before its state has been read.
	f.edit(func(st *githubtest.State) { st.FailOn = "GET issues/7" })
	f.s.resync(ctx)
	if pending, err := f.s.store.PendingFiling(30); err != nil || !pending || f.state().FailOn != "" {
		t.Fatalf("reservation after failed home read = %t, %v, failure remaining %q", pending, err, f.state().FailOn)
	}
	// A failed recent PR page read must not prevent release of this home.
	f.edit(func(st *githubtest.State) {
		st.FailOn = "GET pulls?state=closed&sort=updated&direction=desc&per_page=100"
	})
	f.s.resync(ctx)
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending || f.state().FailOn != "" {
		t.Fatalf("reservation after failed closed PR read = %t, %v, failure remaining %q", pending, err, f.state().FailOn)
	}
	f.s.resync(ctx)
	o, err = f.s.reader.Read(ctx, 30)
	selected = f.selection()
	if err != nil || decide.Parent(o.Facts).Reason == "parent: waiting for filing to finish" || !selected[100] {
		t.Fatalf("abandoned filing still reserved: %v, %v, selection %v", decide.Parent(o.Facts), err, selected)
	}
	f.edit(func(st *githubtest.State) {
		st.Update(100, func(i *github.Issue) { i.State = "closed" })
		st.SubIssues[30] = []github.Issue{st.Issue, st.View(100)}
	})
	if err := f.s.reconcile(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if f.state().View(30).State != "closed" {
		t.Fatal("epic did not close after all sub-issues closed")
	}
}

// Reject releasing every registration with a closed home. A merged pull
// request with unfinished filing must retain it until recovery verifies it.
func TestResyncPreservesClosedHomeFilingRecovery(t *testing.T) {
	t.Run("recent page", func(t *testing.T) { testResyncPreservesClosedHomeFilingRecovery(t, false) })
	t.Run("off page", func(t *testing.T) { testResyncPreservesClosedHomeFilingRecovery(t, true) })
}

// offPageGitHub hides the home's PR from the recent closed page while
// leaving it visible to branch-specific and full-history reads.
type offPageGitHub struct{ githubtest.GitHub }

func (g offPageGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls" && r.URL.Query().Get("state") == "closed" && r.URL.Query().Get("sort") == "updated" {
		// The page is filled by unrelated closed PRs.
		prs := make([]github.PR, 100)
		for i := range prs {
			prs[i].Number, prs[i].State = 200+i, "closed"
		}
		rec := httptest.NewRecorder()
		if err := json.NewEncoder(rec).Encode(prs); err != nil {
			return nil, err
		}
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	}
	return g.GitHub.RoundTrip(r)
}

func testResyncPreservesClosedHomeFilingRecovery(t *testing.T, offPage bool) {
	t.Helper()
	f := newFiling(t, "kind/design")
	a := decidetest.DesignDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	d := filingtest.LeaseDraft()
	d.BlockedBy = []int{8}
	f.postDrafts(a.Started, d)
	f.closeBeforeFiling()
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/100/dependencies/blocked_by" })
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 40 {
		t.Fatalf("expected interrupted merged filing: %v, writes %v", err, f.state().Writes)
	}
	f.reopenStore()
	ctx := context.Background()
	if offPage {
		f.transport.use(offPageGitHub{f.fake()})
	} else {
		// The home's own observation keeps the reservation during a failed page read.
		f.edit(func(st *githubtest.State) {
			st.FailOn = "GET pulls?state=closed&sort=updated&direction=desc&per_page=100"
		})
	}
	for range 3 {
		f.s.resetScheduler()
		f.s.resync(ctx)
		pending, err := f.s.store.PendingFiling(40)
		selected := f.selection()
		if err != nil || !pending || selected[100] || f.state().FailOn != "" {
			t.Fatalf("recovery reservation = %t, %v, selection %v, failure remaining %q", pending, err, selected, f.state().FailOn)
		}
		if !f.s.queued(7) {
			t.Fatal("resync did not queue the closed home")
		}
	}
	f.must()
	f.s.resync(ctx)
	pending, err := f.s.store.PendingFiling(40)
	selected := f.selection()
	if err != nil || pending || !selected[100] {
		t.Fatalf("completed recovery reservation = %t, %v, selection %v", pending, err, selected)
	}
	if len(f.created()) != 1 || len(f.closings()) != 1 || !slices.Equal(f.state().Edges[100], []int{8}) {
		t.Fatalf("recovery did not finish filing: %v", f.state().Writes)
	}
}

// Reject retaining a closed spike's grooming reservation just because its
// merged PR has no closing account and appears on the recent closed page.
func TestResyncReleasesClosedSpikeFiling(t *testing.T) {
	f := newFiling(t, "kind/spike")
	f.addEpic(30)
	f.add(github.Issue{Number: 10, Title: "Waiting issue"})
	pr := githubtest.OpenPR("report-head", true)
	pr.Merged, pr.State, pr.Head.Ref = true, "closed", issue.BranchName(7)
	f.edit(func(st *githubtest.State) {
		st.PR, st.Parent = pr, 30
		st.Edges = map[int][]int{10: {7}}
		st.FailOn = "POST issues/10/dependencies/blocked_by"
		st.ListGraph = true
	})
	a := decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead(pr.Head.SHA))
	a.Answer, a.Report = "answered", "docs/spikes/7-registry.md"
	a.Followups, a.Dependants = spikeFollowups()[:1], []int{10}
	f.record(a)
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 30 {
		t.Fatalf("expected interrupted grooming: %v, writes %v", err, f.state().Writes)
	}
	f.edit(func(st *githubtest.State) { st.Issue.State = "closed" })
	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 30)
	if err != nil || decide.Parent(o.Facts).Reason != "parent: waiting for filing to finish" || f.document().Closing != nil {
		t.Fatalf("expected unfinished grooming reservation: %v, %v", decide.Parent(o.Facts), err)
	}
	f.s.resync(ctx)
	if membership, err := f.s.store.Membership(); err != nil || membership.Homes[7] {
		t.Fatalf("closed spike filing still active: %v, %v", membership.Homes, err)
	}
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending {
		t.Fatalf("closed spike reservation = %t, %v", pending, err)
	}
	o, err = f.s.reader.Read(ctx, 30)
	if err != nil || decide.Parent(o.Facts).Reason == "parent: waiting for filing to finish" {
		t.Fatalf("closed spike still holds epic: %v, %v", decide.Parent(o.Facts), err)
	}
}

// A triage refusal after creating and placing a task must not permanently
// exclude it from selection. A later decision may still adopt it as a match.
func TestTriageFilingReleasesRefusedDraft(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(20)
	f.add(github.Issue{Number: 40, Title: "Prerequisite"})
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 20
		st.Edges = map[int][]int{40: {7}}
		st.ListGraph = true
	})
	d := filingtest.LeaseDraft()
	first := f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body)
	first.Triage.BlockedBy = []int{40}
	f.record(first)
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeRefused || len(f.created()) != 1 || f.parentOf(100) != 20 {
		t.Fatalf("expected refusal after creating a draft: %s, %v", f.outcomes(), f.state().Writes)
	}
	assertNotHeld(t, f)
	f.reopenStore()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[100] {
		t.Fatal("refused triage draft remained unscheduled")
	}
	f.edit(func(st *githubtest.State) { delete(st.Edges, 40) })
	f.record(append(f.ledger(), f.triaged(triageStart.Add(time.Hour), ledger.TriageTask, d.Title, d.Body))...)
	f.must()
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || len(f.created()) != 1 || !slices.Equal(f.state().Edges[7], []int{100}) {
		t.Fatalf("verified match remained unscheduled: %v, edges %v", selected, f.state().Edges)
	}
}

// A refusal after placing a new epic and its child task keeps both
// excluded while the source's filing hold stands. Reject either immediate
// retirement or permanent exclusion after a maintainer releases the hold
// on a home that no longer qualifies for ordinary work.
func TestFilingRefusedDraftsWaitForHoldRelease(t *testing.T) {
	f := newFiling(t, "kind/design")
	a := decidetest.DesignDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.addEpic(20)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	f.add(github.Issue{Number: 9, Title: "Dependent work", Labels: []github.Label{{Name: "kindling"}}})
	d := filingtest.UnderEpic(filingtest.LeaseDraft())
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	f.postDrafts(a.Started, filingtest.SchedulerEpic(), d)
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Edges = map[int][]int{9: {7}}
		st.ListGraph, st.TrackPR = true, true
	})
	f.must()
	assertHeld(t, f)
	if len(f.created()) != 2 || f.parentOf(100) != 20 || f.parentOf(101) != 100 {
		t.Fatalf("expected refusal after placement: %v", f.state().Writes)
	}
	f.reopenStore()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[7] {
		t.Fatal("the dependent work should select the design during the hold")
	}
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected during the hold: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || claimed {
		t.Fatalf("refused epic claim during hold = %t, %v", claimed, err)
	}
	f.drain()
	f.edit(func(st *githubtest.State) { delete(st.Edges, 9) })
	f.removeLabel(issue.LabelActionNeeded)
	f.s.resync(ctx)
	selected = f.selection()
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected before the ledger recorded release: %v", selected)
	}
	if selected[7] || !f.s.queued(7) {
		t.Fatalf("expected release-only reconciliation for the unselected home: %v", selected)
	}
	// The fresh reconcile must respect a hold that reappears after listing.
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.must()
	if !f.document().Ledger.Escalated() {
		t.Fatalf("recorded release despite fresh hold: %s", f.outcomes())
	}
	// Reject skipping a late pull request hold during an unselected home's
	// resync or reconciliation. Its label still holds the drafts after closure.
	f.addOpenPR()
	f.edit(func(st *githubtest.State) { st.AddPRLabel(issue.LabelActionNeeded, "a") })
	f.removeLabel(issue.LabelActionNeeded)
	f.drain()
	f.s.resync(ctx)
	selected = f.selection()
	if selected[7] || !f.s.queued(7) {
		t.Fatalf("expected the unselected home to be queued to record the PR hold: %v", selected)
	}
	f.must()
	f.closePR()
	f.must()
	if !f.document().Ledger.Escalated() {
		t.Fatalf("recorded release despite the labelled closed pull request: %s", f.outcomes())
	}
	f.removePRLabel(issue.LabelActionNeeded)
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeReleased {
		t.Fatalf("expected recorded release: %s", f.outcomes())
	}
	f.s.resync(ctx)
	selected = f.selection()
	if selected[7] {
		t.Fatal("recording release reselected the design for ordinary work")
	}
	if !selected[101] || !selected[100] {
		t.Fatalf("refused drafts remained excluded after release: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || !claimed {
		t.Fatalf("refused epic claim after hold = %t, %v", claimed, err)
	}
}

// Reject retiring a closed recovery home's refused drafts before release, or
// relying on the recent closed-PR page to queue that release.
func TestFilingRefusedDraftsWaitForClosedRecoveryHomeRelease(t *testing.T) {
	f := newFiling(t, "kind/design")
	a := decidetest.DesignDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	d := filingtest.LeaseDraft()
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	f.postDrafts(a.Started, d)
	f.closeBeforeFiling()
	f.edit(func(st *githubtest.State) { st.TrackPR = true })
	f.must()
	assertHeld(t, f)
	if !f.document().Ledger.Escalated() {
		t.Fatalf("expected recorded hold: %s", f.outcomes())
	}
	if len(f.created()) != 1 || f.parentOf(100) != 40 || len(f.closings()) != 0 {
		t.Fatalf("expected refusal after placement with closing pending: %v", f.state().Writes)
	}

	f.transport.use(offPageGitHub{f.fake()})
	ctx := context.Background()
	for _, labelRemoved := range []bool{false, true} {
		if labelRemoved {
			f.drain()
			f.removeLabel(issue.LabelActionNeeded)
		}
		f.s.resync(ctx)
		m, err := f.s.store.Membership()
		selected := f.selection()
		if err != nil || !m.RefusedHomes[7] || !m.Pending[100] || selected[100] {
			t.Fatalf("refused draft before release (label removed = %t): retained=%t, selected=%t, err=%v",
				labelRemoved, m.Pending[100], selected[100], err)
		}
	}
	if !f.s.queued(7) {
		t.Fatal("resync did not queue the closed home for release")
	}
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeReleased {
		t.Fatalf("expected recorded release: %s", f.outcomes())
	}
	f.s.resync(ctx)
	m, err := f.s.store.Membership()
	selected := f.selection()
	if err != nil || m.RefusedHomes[7] || m.Pending[100] || !selected[100] {
		t.Fatalf("refused draft after release: retained=%t, selected=%t, err=%v", m.Pending[100], selected[100], err)
	}
}

// Reject keeping refused drafts reserved after the maintainer closes their
// held home, even though no merged PR can bring the home back into reconcile.
func TestFilingRefusedDraftsRetireWhenHeldHomeCloses(t *testing.T) {
	f := newFiling(t, "kind/design")
	f.addEpic(40)
	f.addEpic(20)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	f.add(github.Issue{Number: 9, Title: "Dependent work", Labels: []github.Label{{Name: "kindling"}}})
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 40
		st.Edges = map[int][]int{9: {7}}
		st.ListGraph, st.TrackPR = true, true
	})
	d := filingtest.UnderEpic(filingtest.LeaseDraft())
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	// File from the issue itself, as closure-mode filing does without a PR.
	_, err := f.fileDrafts(filingtest.SchedulerEpic(), d)
	if !isRefusal(err) || len(f.created()) != 2 || f.parentOf(100) != 20 || f.parentOf(101) != 100 {
		t.Fatalf("expected refusal after placement: %v, writes %v", err, f.state().Writes)
	}
	ctx := context.Background()
	if err := f.s.handOver(ctx, observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: f.state().Issue}}}, decide.FixedStatement(ledger.CauseTriage, err.Error())); err != nil {
		t.Fatal(err)
	}
	assertHeld(t, f)
	f.reopenStore()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[7] || !f.document().Ledger.Escalated() {
		t.Fatalf("expected selected home with a recorded hold: %v, %s", selected, f.outcomes())
	}
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected during the hold: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || claimed {
		t.Fatalf("refused epic claim during hold = %t, %v", claimed, err)
	}
	f.edit(func(st *githubtest.State) { st.Issue.State = "closed" })
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || !selected[101] {
		t.Fatalf("refused drafts remained excluded after home closed: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || !claimed {
		t.Fatalf("refused epic claim after home closed = %t, %v", claimed, err)
	}
	if !f.document().Ledger.Escalated() || slices.ContainsFunc(f.ledger(), func(a ledger.Attempt) bool { return a.Outcome == ledger.OutcomeReleased }) {
		t.Fatalf("closing the home changed its hold ledger: %s", f.outcomes())
	}
}

// A split whose marker cannot fit is refused before any filing effects.
// The abandoned triage must not leave a reservation on the parent epic.
func TestTriageSplitRefusalLeavesNoRegistration(t *testing.T) {
	f := newFiling(t)
	f.addEpic(30)
	f.edit(func(st *githubtest.State) {
		st.Parent = 30
		st.Issue.Body = strings.Repeat("x", issue.MaxCommentBody)
	})
	f.record(decidetest.TriageRow(replanDecision(ledger.TriageSplit, ""), func(a *ledger.Attempt) {
		a.TriageTarget = &ledger.TriageTarget{}
	}))
	f.must()
	last := f.document().Ledger.Last()
	if last.Outcome != ledger.OutcomeRefused || !strings.Contains(last.Detail, "no room to record the pending split") {
		t.Fatalf("expected marker size refusal, got %+v", last)
	}
	f.reopenStore()
	if claimed, err := f.s.store.ClaimEpic(30, 0, ""); err != nil || !claimed {
		t.Fatalf("refused split still reserves the parent: %t, %v", claimed, err)
	}
	if f.writes("POST issues") != 0 || f.writes("PATCH issues/7") != 0 {
		t.Fatalf("refused split made filing writes: %v", f.state().Writes)
	}
}

// triagedDefect is a triage entry for the action that says what kind of defect
// the issue it files fixes.
func (f *fixture) triagedDefect(action, defect string) ledger.Attempt {
	d := filingtest.LeaseDraft()
	a := f.triaged(triageStart, action, d.Title, d.Body)
	a.Triage.Defect = defect
	return a
}

// createdLabels is the sorted label set of the one issue a test's triage opened.
func (f *fixture) createdLabels() []string {
	f.t.Helper()
	made := f.created()
	if len(made) != 1 {
		f.t.Fatalf("%d issues filed", len(made))
	}
	var names []string
	for _, l := range f.state().View(made[0].Number).Labels {
		names = append(names, l.Name)
	}
	slices.Sort(names)
	return names
}

// assertFiledPriority also checks the complete label set for migrated writes.
// Rejects misclassifying a defect or assigning the top priority to every defect.
func TestTriageLabelsADefect(t *testing.T) {
	for name, tt := range map[string]struct {
		action, defect, option string
		want                   []string
	}{
		"none":                  {ledger.TriageTask, issue.DefectNone, "", []string{"kind/task", "kindling"}},
		"a ledger entry before": {ledger.TriageTask, "", "", []string{"kind/task", "kindling"}},
		"merged":                {ledger.TriageTask, issue.DefectMerged, "", []string{"bug", "kind/task", "kindling"}},
		"fails a check":         {ledger.TriageTask, issue.DefectFailsCheck, "p0", []string{"bug", "kind/task", "kindling"}},
		"a design that fails":   {ledger.TriageDesign, issue.DefectFailsCheck, "p0", []string{"bug", "kind/design"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			f.record(f.triagedDefect(tt.action, tt.defect))

			f.must()

			if got := f.createdLabels(); !slices.Equal(got, tt.want) {
				t.Errorf("labels %v, want %v", got, tt.want)
			}
			githubtest.AssertPriority(t, f.created()[0], tt.option)
		})
	}
}

// Rejects adding the labels to whatever issue stands for the draft, which would
// overrule a priority the maintainer set.
func TestRepeatedDefectKeepsItsLabels(t *testing.T) {
	f := newFiling(t)
	d := filingtest.LeaseDraft()
	f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, Labels: []github.Label{{Name: "priority/p1"}}, FieldValues: githubtest.PriorityValue("p3")})
	f.record(f.triagedDefect(ledger.TriageTask, issue.DefectFailsCheck))

	f.must()

	st := f.state()
	if got := st.View(50).FieldOption("Priority"); got != "p3" {
		t.Errorf("matched issue Priority = %q, want p3", got)
	}
	var labels []string
	for _, l := range st.View(50).Labels {
		labels = append(labels, l.Name)
	}
	if len(f.created()) != 0 || !slices.Equal(st.Edges[7], []int{50}) || !slices.Equal(labels, []string{"priority/p1"}) {
		t.Errorf("created %d, edges %v, labels %v", len(f.created()), st.Edges, labels)
	}
	for _, w := range st.Writes {
		if strings.Contains(w, "issues/50/labels") {
			t.Errorf("wrote %q", w)
		}
	}
}

// schedulerEpic is an epic draft under epic 20.
// underEpic places d under the first draft, an epic.
func TestKindlingTriagePriorityOnCreation(t *testing.T) {
	f := newFiling(t)
	a := f.triagedDefect(ledger.TriageTask, issue.DefectMerged)
	a.Triage.KindlingChange = true
	f.record(a)

	f.must()

	if got, want := f.createdLabels(), []string{issue.LabelBug, issue.LabelTask, "kindling"}; !slices.Equal(got, want) {
		t.Errorf("triage labels %v, want %v", got, want)
	}
	githubtest.AssertPriority(t, f.created()[0], "p0")
}

// Reject an all-closed observation that wins over an interrupted filing from
// another home, even when the new issue's creation response was lost.
func TestFilingExcludesStaleEpicCloseAcrossRestart(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.edit(func(st *githubtest.State) {
		st.SubIssues = map[int][]github.Issue{20: {subIssue(21, "closed", "completed")}}
		st.FailOn, st.Lost = "POST issues", true
	})
	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 20)
	if err != nil || decide.Parent(o.Facts).Kind != decide.ActCloseParent {
		t.Fatalf("initial observation: %+v, %v", o, err)
	}
	d := filingtest.LeaseDraft()
	d.Parent = 20
	if _, err := f.fileDrafts(d); err == nil {
		t.Fatal("expected lost response to create")
	}
	f.reopenStore()
	if err := f.s.parents.Close(ctx, o); err != nil {
		t.Fatal(err)
	}
	if f.state().View(20).State != "open" || f.writes("POST issues/20/comments") != 0 {
		t.Fatal("stale observation closed epic during filing")
	}
	f.edit(func(st *githubtest.State) { st.ListGraph = true })
	f.s.resync(ctx)
	selected := f.selection()
	if selected[100] {
		t.Fatal("new issue was selected before placement was verified")
	}
	f.mustFile(d)
	if err := f.s.parents.Close(ctx, o); err != nil {
		t.Fatal(err)
	}
	if f.state().View(20).State != "open" || f.parentOf(100) != 20 {
		t.Fatal("stale observation ignored the newly placed open child")
	}
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] {
		t.Fatal("verified issue did not join selection")
	}
}

// Reject a registration that accepts a destination while its closure is
// claimed, or that attaches to it after the claim has completed.
func TestFilingCannotAttachToClaimedEpic(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.edit(func(st *githubtest.State) {
		st.SubIssues = map[int][]github.Issue{20: {subIssue(21, "closed", "completed")}}
	})
	ctx := context.Background()
	if claimed, err := f.s.store.ClaimEpic(20, 0, ""); err != nil || !claimed {
		t.Fatalf("claim = %t, %v", claimed, err)
	}
	f.reopenStore()
	d := filingtest.LeaseDraft()
	d.Parent = 20
	if _, err := f.fileDrafts(d); err == nil || isRefusal(err) || len(f.state().Writes) != 0 {
		t.Fatalf("filing did not wait for claim: %v, writes %v", err, f.state().Writes)
	}
	if err := f.s.reconcile(ctx, 20); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.writes("POST issues") != 0 || f.writes("POST issues/20/sub_issues") != 0 {
		t.Fatalf("filing attached to closed epic: %v, writes %v", err, f.state().Writes)
	}
}

// fillBlockers reproduces the relation in issue 1133, with 83 closed blockers
// and the requested number of open blockers. The links survive closure.
func (f *fixture) fillBlockers(waiting, open int) {
	f.t.Helper()
	f.edit(func(st *githubtest.State) { st.FillBlockers(waiting, open) })
}

// Reject repeatedly raising a filing hold after its release or closing a
// merged source without its required dependency.
func TestMergedDependencyRefusalSettles(t *testing.T) {
	for _, mode := range []string{"capacity", "422", "repaired"} {
		t.Run(mode, func(t *testing.T) {
			f := newFiling(t, "kind/design")
			a := decidetest.DesignDone("h1")
			a.Started = time.Now()
			mergedDesign(f, a)
			f.add(github.Issue{Number: 10, Title: "Waiting issue"})
			d := filingtest.LeaseDraft()
			d.Blocks = []int{10}
			f.postDrafts(a.Started, d)
			const write = "POST issues/10/dependencies/blocked_by"
			if mode == "422" {
				f.fillBlockers(10, 16)
				f.edit(func(st *githubtest.State) { st.RefuseLink = write })
			} else {
				f.fillBlockers(10, 17)
			}
			f.must()
			assertHeld(t, f)
			f.removeLabel(issue.LabelActionNeeded)
			if mode == "repaired" {
				f.edit(func(st *githubtest.State) { st.Edges[10] = st.Edges[10][:99] })
			}
			f.must() // records release
			f.reopenStore()
			f.must() // revalidates the filing
			f.reopenStore()
			f.must()
			f.must()
			if mode == "repaired" {
				if f.state().Issue.State != "closed" || f.writes(write) != 1 {
					t.Fatalf("repaired filing: %v", f.state().Writes)
				}
				return
			}
			want := 0
			if mode == "422" {
				want = 2 // initial refusal and explicit release's single retry
			}
			last := f.document().Ledger.Last()
			if last.Outcome != ledger.OutcomeFilingRefused || len(f.statements()) != 1 || f.writes(write) != want ||
				f.state().Issue.State != "open" || f.writes("POST issues") != 1 {
				t.Fatalf("unsettled refusal: %+v, writes %v", last, f.state().Writes)
			}
			assertNotHeld(t, f)
		})
	}
}

func TestDuplicateIsNotFiled(t *testing.T) {
	existing := filingtest.LeaseDraft()
	existing.Title = "Parse the lease file"
	t.Run("an open issue", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: existing.Title, Body: existing.Body})
		f.add(github.Issue{Number: 40, Title: "Forty", Body: "Waits for the lease parser"})
		d := filingtest.LeaseDraft()
		d.Blocks = []int{40}

		first := f.mustFile(d)
		written := len(f.state().Writes)
		second := f.mustFile(d)

		st := f.state()
		if f.writes("POST issues") != 0 || !first[0].Matched || first[0].Issue.Number != 50 || second[0].Issue.Number != 50 {
			t.Errorf("standing %+v then %+v, writes %q", first[0], second[0], st.Writes)
		}
		if len(st.Writes) != written {
			t.Errorf("the second pass wrote %q", st.Writes[written:])
		}
		comments := f.commentsOn(50, "the lease parser rejects a truncated entry.")
		if len(comments) != 1 || strings.Contains(comments[0], "**Design:**") {
			t.Errorf("comments %q", comments)
		}
		if !slices.Equal(st.Edges[40], []int{50}) {
			t.Errorf("#40 blocked by %v", st.Edges[40])
		}
	})
}

// Reject filing that drops the workflow on a match, adds it to the acceptance
// section of a new issue, or places it inside an unclosed fence in the draft.
func TestDraftWorkflowIsPublished(t *testing.T) {
	d := filingtest.LeaseDraft()
	d.Body = "Read leases from disk.\n\n**Done when:** The command rejects a malformed lease."
	d.Workflow = &roles.OperatorWorkflow{
		Start: "A runner with leases on disk", Commands: "seter-runner --check-leases",
		Progress: "Each malformed lease is named.", Errors: "Remove the named lease and rerun.", End: "Every lease parses.",
	}
	workflow := d.Workflow.Markdown()
	t.Run("matching open issue", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body})

		first := f.mustFile(d)
		written := len(f.state().Writes)
		second := f.mustFile(d)

		if !first[0].Matched || first[0].Issue.Number != 50 || second[0].Issue.Number != 50 || f.writes("POST issues") != 0 {
			t.Fatalf("standing %+v then %+v, writes %q", first[0], second[0], f.state().Writes)
		}
		if st := f.state(); st.View(50).Body != d.Body || len(st.Writes) != written {
			t.Errorf("matched issue changed or repeat wrote again: %q", st.Writes)
		}
		comments := f.commentsOn(50, issue.MarkerPrefix(issue.KindDraft))
		if len(comments) != 1 || !strings.Contains(comments[0], workflow+issue.DoneWhen(d.Body)) {
			t.Errorf("duplicate comments lack the workflow and acceptance criteria: %q", comments)
		}
	})
	for name, suffix := range map[string]string{"terminal acceptance section": "", "unclosed fence": "\n\n```text\nmalformed lease"} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			d := d
			d.Body += suffix
			got := f.mustFile(d)[0].Issue

			if !strings.HasPrefix(got.Body, workflow+d.Body) {
				t.Errorf("workflow must precede the submitted body:\n%s", got.Body)
			}
			want, _ := issues.Section(d.Body, issue.DoneWhenName)
			section, ok := issues.Section(got.Body, issue.DoneWhenName)
			if !ok || !strings.HasPrefix(section, want) || strings.Contains(section, "**Intended operator workflow**") {
				t.Errorf("filed acceptance section %q, want %q without the workflow", section, want)
			}
		})
	}
}
