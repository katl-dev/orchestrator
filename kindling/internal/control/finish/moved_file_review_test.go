package finish_test

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review/reviewtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// movedFileReviewed is a delivery whose merged head's review asks for one
// follow-up, which it returns with the observation of it.
func movedFileReviewed(t *testing.T) (*movedFileDelivery, observe.Observation, jobstest.ReviewFinding, issue.Draft) {
	t.Helper()
	finding, check := jobstest.TrialReviewFinding()
	r := reviewtest.Stored(t, []jobstest.ReviewFinding{finding}, []jobstest.ReviewCheck{check}, nil)
	r.Head, r.ReviewerRole = "h1", config.RoleReviewer
	d := newMovedFileDelivery(t)
	o := d.merged()
	o.Reviews = []issue.Review{r}
	o.Review = &o.Reviews[0]
	return d, o, finding, *r.Findings[0].Draft
}

// pass runs Merged as a later reconcile would, over a re-read issue.
func (d *movedFileDelivery) pass(o observe.Observation) error {
	o.Issue = d.tracker.State().View(7)
	st, err := d.done.Merged(d.t.Context(), o)
	if st != nil {
		d.t.Fatalf("statement = %+v", st)
	}
	return err
}

func (d *movedFileDelivery) mustPass(o observe.Observation) {
	d.t.Helper()
	if err := d.pass(o); err != nil {
		d.t.Fatal(err)
	}
}

func (d *movedFileDelivery) provenance(n int) issue.FiledReviewFollowUp {
	d.t.Helper()
	doc, err := d.docs.Load(n)
	if err != nil || len(doc.FiledReviewFollowUps) != 1 {
		d.t.Fatalf("issue %d has review follow-ups %+v, want exactly one: %v", n, doc.FiledReviewFollowUps, err)
	}
	return doc.FiledReviewFollowUps[0]
}

func (d *movedFileDelivery) home() issue.Document {
	d.t.Helper()
	doc, err := d.docs.Load(7)
	if err != nil {
		d.t.Fatal(err)
	}
	return doc
}

// Reject re-creating a matched draft after intake loses the match, crediting
// a previously filed issue without creation evidence, or using edited text
// as the original revision after an interrupted create.
func TestMergedReviewFilingRecoversProvenance(t *testing.T) {
	for _, mode := range []string{"lost create", "unverified placement", "edited title", "edited body", "edited match", "pre-existing origin"} {
		t.Run(mode, func(t *testing.T) {
			f, o, finding, d := movedFileReviewed(t)
			number, wantCreates, exclusion := 100, 1, ""
			switch mode {
			case "lost create", "edited title", "edited body":
				f.tracker.Edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues", true })
			case "unverified placement":
				f.tracker.Edit(func(st *githubtest.State) { st.HideParent = 40 })
			case "edited match":
				number, wantCreates, exclusion = 50, 0, "matched-issue"
				f.tracker.Add(github.Issue{Number: number, Title: d.Title, Body: d.Body})
				f.tracker.Edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues/50/comments", true })
			case "pre-existing origin":
				number, wantCreates, exclusion = 50, 0, "unverified-creation"
				title, body, err := filing.DraftText(70, "_Filed by kindling from #70, the pull request for #7._", d)
				if err != nil {
					t.Fatal(err)
				}
				f.tracker.Add(github.Issue{Number: number, Title: title, Body: body})
			}

			if mode != "pre-existing origin" {
				if err := f.pass(o); err == nil || f.tracker.State().Issue.State != "open" {
					t.Fatalf("expected an interrupted filing: %v, writes %v", err, f.tracker.State().Writes)
				}
				if mode != "edited match" {
					i := f.tracker.State().View(number)
					mark, err := issue.OriginOf(i, movedFileTrusts)
					if err != nil || mark == nil {
						t.Fatalf("expected the created issue to survive: %v, writes %v", err, f.tracker.State().Writes)
					}
					if claimed, err := f.docs.ClaimEpic(number, mark.For, mark.DraftKey()); err != nil || claimed {
						t.Fatalf("created issue was released before filing completed: claim %t, %v", claimed, err)
					}
				}
			}
			original := f.tracker.State().View(number)
			f.reopenDocs()
			f.tracker.Edit(func(st *githubtest.State) {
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
			f.mustPass(o)
			f.reopenDocs()
			f.mustPass(o)
			if f.tracker.WriteCount("POST issues") != wantCreates || f.tracker.State().Issue.State != "closed" {
				t.Fatalf("filing did not close using the original issue: %v", f.tracker.State().Writes)
			}
			if mode == "edited match" && len(f.tracker.CommentsOn(number, issue.MarkerPrefix(issue.KindDraft))) != 1 {
				t.Fatal("the original match should get one comment")
			}
			got := f.provenance(number)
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
			f, o, finding, d := movedFileReviewed(t)
			key := d.FilingKey()
			origin := issue.ReviewFollowUpOrigin{Head: "h1", Round: 1, Finding: 1, At: finding.At}
			if tc.retry {
				now := time.Now()
				closed := now.Add(-24 * time.Hour)
				f.tracker.Add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, State: "closed", ClosedAt: &closed})
				f.tracker.Edit(func(st *githubtest.State) { st.FailOn = "POST issues" })
				if err := f.pass(o); err == nil || len(f.tracker.Created()) != 0 || f.tracker.State().Issue.State != "open" {
					t.Fatalf("expected a failed create with no new issue: %v, writes %v", err, f.tracker.State().Writes)
				}
				intent, ok := f.home().ReviewFilings[70][key]
				if !ok || intent.Matched != 0 || !intent.Origin.Equal(origin) || intent.Revision.Body == "" {
					t.Fatalf("expected a stored create intent, got %+v", intent)
				}
				f.reopenDocs()
				older := now.Add(-31 * 24 * time.Hour)
				f.tracker.Edit(func(st *githubtest.State) {
					st.Update(50, func(i *github.Issue) { i.ClosedAt = &older })
				})
			} else {
				stale := origin
				stale.Head = "earlier-head"
				if err := f.docs.Edit(7, func(d *issue.Document) {
					if d.ReviewFilings == nil {
						d.ReviewFilings = map[int]map[string]issue.ReviewFiling{}
					}
					if d.ReviewFilings[70] == nil {
						d.ReviewFilings[70] = map[string]issue.ReviewFiling{}
					}
					d.ReviewFilings[70][key] = issue.ReviewFiling{
						Origin:   stale,
						Matched:  tc.matched,
						Revision: filing.Revision("Earlier title", "Earlier body"),
					}
				}); err != nil {
					t.Fatal(err)
				}
			}

			f.mustPass(o)
			filed := f.tracker.Created()
			if len(filed) != 1 || f.tracker.State().Issue.State != "closed" {
				t.Fatalf("expected one created issue and a closed source, writes %v", f.tracker.State().Writes)
			}
			if tc.retry && strings.Contains(filed[0].Body, "This resembles #50") {
				t.Errorf("filed body mentions the expired lookalike: %q", filed[0].Body)
			}
			got := f.provenance(filed[0].Number)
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
			f, o, _, d := movedFileReviewed(t)
			f.tracker.Add(github.Issue{Number: 50, Title: d.Title, Body: d.Body})
			failOn, reason := "POST issues/50/comments", "not_planned"
			if mode == "saved standing only" {
				failOn, reason = "POST issues/7/comments", "completed"
			}
			f.tracker.Edit(func(st *githubtest.State) { st.FailOn = failOn })
			if err := f.pass(o); err == nil || f.tracker.State().Issue.State != "open" || f.tracker.State().FailOn != "" {
				t.Fatalf("expected filing to stop at %s: %v, writes %v", failOn, err, f.tracker.State().Writes)
			}
			if mode == "saved standing only" {
				if got := f.home().Filed[70][d.Key]; got != 50 {
					t.Fatalf("original standing = #%d, want #50", got)
				}
				if err := f.docs.Edit(7, func(doc *issue.Document) { delete(doc.ReviewFilings[70], d.Key) }); err != nil {
					t.Fatal(err)
				}
			}
			f.tracker.Edit(func(st *githubtest.State) {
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
				f.tracker.Edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues", true })
				if err := f.pass(o); err == nil || f.tracker.State().Issue.State != "open" || f.tracker.WriteCount("POST issues") != 1 {
					t.Fatalf("expected an interrupted create: %v, writes %v", err, f.tracker.State().Writes)
				}
				if body := f.tracker.State().View(number).Body; strings.Count(body, "This resembles #50") != 1 {
					t.Fatalf("new issue should mention the recently closed match once: %q", body)
				}
				f.reopenDocs()
				f.tracker.Edit(func(st *githubtest.State) {
					st.SetIssueState(50, "open", "")
					st.Update(50, func(i *github.Issue) { i.ClosedAt = nil })
				})
			case "another match":
				number, wantCreates, exclusion = 51, 0, "matched-issue"
				f.tracker.Add(github.Issue{Number: number, Title: d.Title, Body: d.Body})
			}
			f.mustPass(o)
			if mode == "deleted match" {
				f.reopenDocs()
				f.mustPass(o)
				if f.tracker.WriteCount(failOn) != 1 {
					t.Errorf("duplicate comment was retried after its destination disappeared: %v", f.tracker.State().Writes)
				}
			}
			if f.tracker.WriteCount("POST issues") != wantCreates || f.tracker.State().Issue.State != "closed" {
				t.Fatalf("filing did not complete with %d creates: %v", wantCreates, f.tracker.State().Writes)
			}
			closing := f.tracker.CommentsOn(7, issue.MarkerPrefix(issue.KindClosing))
			isMatch := mode == "another match"
			if len(closing) != 1 || !strings.Contains(closing[0], fmt.Sprintf("- #%d ", number)) ||
				strings.Contains(closing[0], "an existing issue stands") != isMatch {
				t.Fatalf("closing comment should name #%d (matched %t): %q", number, isMatch, closing)
			}
			doc := f.home()
			if got := doc.Filed[70][d.Key]; got != number {
				t.Errorf("standing = #%d, want #%d", got, number)
			}
			if isMatch && doc.ReviewFilings[70][d.Key].Matched != number {
				t.Errorf("replayed filing did not pin #%d: %+v", number, doc.ReviewFilings[70][d.Key])
			}
			ghIssue := f.tracker.State().View(number)
			got := f.provenance(number)
			if got.Exclusion != exclusion || got.Revision != filing.Revision(ghIssue.Title, ghIssue.Body) {
				t.Errorf("recovered provenance = %+v, want the issue's revision and exclusion %q", got, exclusion)
			}
		})
	}
}

func movedFileTrusts(login string) bool { return login == "me" }

// reopenDocs stands in for a new process over the same store.
func (d *movedFileDelivery) reopenDocs() {
	d.t.Helper()
	controltest.RestartStore(d.t, d.docs, "o/r", slog.New(slog.DiscardHandler))
}
