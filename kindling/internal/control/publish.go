package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func keyMarker(kind, key string) string {
	return markerPrefix(kind) + "key:" + key + " -->"
}

func timeKey(t time.Time) string {
	return t.UTC().Format("20060102T150405.000000000Z")
}

func (d *display) setAddress(c github.Comment) {
	d.ID, d.URL, d.CreatedAt = c.ID, c.HTMLURL, c.CreatedAt
}

func (d display) text() string {
	suffix := "\n\n" + d.Marker + "\n"
	body := d.Body
	if limit := maxCommentBody - len(suffix); len(body) > limit {
		body = truncateBytes(body, limit-len("…"))
	}
	return body + suffix
}

func setDisplay(d **display, destination int, marker, body string) {
	if *d == nil {
		*d = &display{Destination: destination, Marker: marker, Body: body, Pending: true}
	} else if (*d).Body != body {
		(*d).Body, (*d).Pending = body, true
	}
}

func addRecord[T any](records *[]displayRecord[T], value T, destination int, marker, body string) {
	for _, r := range *records {
		if r.Display.Marker == marker {
			return
		}
	}
	*records = append(*records, displayRecord[T]{Value: value, Display: display{
		Destination: destination, Marker: marker, Body: body, Pending: true,
	}})
}

func (d *issueDocument) showLedger(n int) {
	setDisplay(&d.LedgerDisplay, n, keyMarker(kindLedger, "ledger"), renderLedger(d.Ledger))
}

func (d *issueDocument) addAttemptDrafts(n int, a Attempt, drafts []draft) {
	value := attemptDrafts{Started: a.Started, Drafts: drafts}
	addRecord(&d.Drafts, value, n, keyMarker(kindDrafts, timeKey(a.Started)), renderDrafts(a.Role, value))
}

func (s *Kindling) publishInterruptedLedgers(ctx context.Context, pending []int) {
	for _, n := range pending {
		if err := s.publishDisplays(ctx, n, func(doc *issueDocument, visit func(*display)) {
			if d := doc.LedgerDisplay; d != nil && d.Pending {
				visit(d)
			}
		}); err != nil {
			s.log.Warn("publish interrupted attempts", "issue", n, "err", err)
		}
	}
}

func (s *Kindling) recordDisplay(ctx context.Context, n int, edit func(*issueDocument)) error {
	if err := s.store.edit(n, edit); err != nil {
		return err
	}
	return s.publishPending(ctx, n)
}

// recordJobDisplay reports activity for publications by the issue's own job.
// Other publishers can record on an issue whose job is doing separate work.
// A reconcile pass that publishes the same record has no job and passes nil.
func (s *Kindling) recordJobDisplay(ctx context.Context, j *job, n int, edit func(*issueDocument)) error {
	defer j.showStep(updatingGitHub)()
	return s.recordDisplay(ctx, n, edit)
}

func (s *Kindling) publishPending(ctx context.Context, n int) error {
	return s.publishDisplays(ctx, n, (*issueDocument).displays)
}

// Hold the issue lock through publication and address recording. A write that
// reached GitHub without recording its address is found by its exact key.
func (s *Kindling) publishDisplays(ctx context.Context, n int, selectDisplays func(*issueDocument, func(*display))) error {
	defer s.store.lock(n)()
	doc, err := s.store.read(n)
	if err != nil {
		return err
	}
	// A staged draft has a display, but only a completed attempt can
	// publish it. Imported addresses remain valid even for older rows.
	waiting := make(map[*display]bool)
	for i := range doc.Drafts {
		r := &doc.Drafts[i]
		if r.Display.ID == 0 && !slices.ContainsFunc(doc.Ledger.Attempts, func(a Attempt) bool {
			return a.Started.Equal(r.Value.Started) && a.Outcome == outcomeDone
		}) {
			waiting[&r.Display] = true
		}
	}
	selectDisplays(&doc, func(d *display) {
		// A duplicate display on another issue can also be settled without an
		// address when that issue has been deleted.
		duplicate := d.Destination != n && strings.HasPrefix(d.Marker, markerPrefix(kindDraft))
		if waiting[d] || err != nil || (!d.Pending && (d.ID != 0 || duplicate)) {
			return
		}
		err = s.publish(ctx, d)
		if duplicate && github.IsNotFound(err) {
			// Optional publication on a deleted match must not prevent filing
			// from rechecking the pin. Confirm the issue itself is missing.
			if _, lookupErr := s.gh.Issue(ctx, d.Destination); github.IsNotFound(lookupErr) {
				d.Pending = false
				err = nil
			} else if lookupErr != nil {
				err = lookupErr
			}
		}
		if err == nil {
			err = s.store.save(n, &doc)
		}
	})
	return err
}

func (s *Kindling) publish(ctx context.Context, d *display) error {
	body := d.text()
	if d.ID != 0 {
		return s.updateDisplay(ctx, d, body)
	}

	comments, err := s.gh.Comments(ctx, d.Destination)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(comments, func(c github.Comment) bool {
		return s.trusts(c.User.Login) && strings.Contains(c.Body, d.Marker)
	})
	var posted github.Comment
	if i >= 0 {
		posted = comments[i]
	} else {
		posted, err = s.gh.CreateComment(ctx, d.Destination, body)
		if err != nil {
			return err
		}
	}
	if posted.ID == 0 {
		return fmt.Errorf("comment on #%d has no GitHub ID", d.Destination)
	}
	d.setAddress(posted)
	if i >= 0 && posted.Body != body {
		// A singleton may have a newer desired body than the recovered POST.
		return s.updateDisplay(ctx, d, body)
	}
	d.Pending = false
	return nil
}

func (s *Kindling) updateDisplay(ctx context.Context, d *display, body string) error {
	if err := s.gh.UpdateComment(ctx, d.ID, body); err != nil && !github.IsNotFound(err) {
		return err
	}
	d.Pending = false
	return nil
}

func (d *issueDocument) editPR(n int, edit func(*pullRequestRecords)) {
	if d.PullRequests == nil {
		d.PullRequests = make(map[int]pullRequestRecords)
	}
	pr := d.PullRequests[n]
	edit(&pr)
	d.PullRequests[n] = pr
}

// recordReview stores the verdict with its attempts. Publication can retry the
// comment by its marker without running the reviewer or checker again.
func (s *Kindling) recordReview(ctx context.Context, j *job, pr int, r Review, rec Attempt, checks ...Attempt) error {
	n := j.issue
	marker := keyMarker(kindReview, timeKey(rec.Started))
	return s.recordJobDisplay(ctx, j, n, func(d *issueDocument) {
		d.completeAttempt(n, rec)
		for _, a := range checks {
			d.completeAttempt(n, a)
		}
		d.editPR(pr, func(p *pullRequestRecords) {
			addRecord(&p.Reviews, r, pr, marker, renderReview(r))
		})
	})
}

// carryReview keeps the full review in the store and points its new display
// to the original comment. As with recordReview, publication uses the stored
// marker to recover a comment whose create response was lost.
func (s *Kindling) carryReview(ctx context.Context, j *job, pr int, source Review, head, note string, rec Attempt) error {
	n := j.issue
	marker := keyMarker(kindReview, timeKey(rec.Started))
	return s.recordJobDisplay(ctx, j, n, func(d *issueDocument) {
		d.completeAttempt(n, rec)
		d.carryReview(pushReview{PR: pr, Source: source, Note: note}, head, marker)
	})
}

func (p *pullRequestRecords) findReview(source Review) *displayRecord[Review] {
	for i := len(p.Reviews) - 1; i >= 0; i-- {
		record := &p.Reviews[i]
		r := record.Value
		if r.Head == source.Head && r.Risky == source.Risky && r.PlanStarted.Equal(source.PlanStarted) {
			return record
		}
	}
	return nil
}

func (d *issueDocument) carryReview(carry pushReview, head, marker string) {
	d.editPR(carry.PR, func(p *pullRequestRecords) {
		r := carry.Source
		origin, url := r.Head, ""
		if record := p.findReview(r); record != nil {
			if c := record.Value.Carried; c != nil {
				origin, url = c.Origin, c.URL
			} else {
				url = record.Display.URL
			}
		}

		r.Carried = &carriedReview{From: r.Head, Note: carry.Note, Origin: origin, URL: url}
		r.Head = head
		addRecord(&p.Reviews, r, carry.PR, marker, renderReview(r))
	})
}

func (d *issueDocument) dropNits(pr int, source Review, reason string) {
	d.editPR(pr, func(p *pullRequestRecords) {
		if record := p.findReview(source); record != nil {
			record.Value.Nits = reviewNits{Status: nitDropped, Reason: reason}
			record.Display.Body = renderReview(record.Value)
			record.Display.Pending = true
		}
	})
}

// The attempt's marker deduplicates each report in addRecord and on GitHub
// when publish retries a comment whose address was not yet stored.
func (s *Kindling) recordScout(ctx context.Context, j *job, pr int, report scoutReport, rec Attempt) error {
	n := j.issue
	return s.recordJobDisplay(ctx, j, n, func(d *issueDocument) {
		d.completeAttempt(n, rec)
		d.editPR(pr, func(p *pullRequestRecords) {
			addRecord(&p.Scouts, report, pr, keyMarker(kindScout, timeKey(report.Started)), renderScoutReport(report))
		})
	})
}

// addRecord deduplicates a repeated pass by the attempt's start-time marker.
func (s *Kindling) recordArchitecture(ctx context.Context, j *job, n, pr int, attempts ...Attempt) error {
	return s.recordJobDisplay(ctx, j, n, func(d *issueDocument) {
		d.editPR(pr, func(p *pullRequestRecords) {
			for _, a := range attempts {
				addRecord(&p.Architectures, a.Started, pr, keyMarker(kindArchitecture, timeKey(a.Started)), renderArchitecture(a))
			}
		})
	})
}

// The ledger can be committed before its PR display. Recover that display
// before taking another step, including on heads with a correctness verdict.
func (s *Kindling) recoverArchitectureRecords(ctx context.Context, o observed, doc issueDocument) error {
	if o.pr == nil || o.designReview() || o.issue.State != "open" {
		return nil
	}
	head, scope, pr := o.pr.Head.SHA, o.planScope(), o.pr.Number
	recorded := map[string]bool{}
	for _, p := range doc.PullRequests {
		for _, r := range p.Architectures {
			recorded[timeKey(r.Value)] = true
		}
	}
	var missing []Attempt
	for _, a := range o.ledger.Attempts {
		if a.Role != config.RoleArchitecture || (!a.archJudgment() && a.Outcome != outcomeMore && len(a.SpreadCandidates) == 0) ||
			a.Started.IsZero() || recorded[timeKey(a.Started)] {
			continue
		}
		if a.PR == pr || a.PR == 0 && a.PlanStarted.Equal(scope) && o.ledger.keptChange(head, a.Head) {
			missing = append(missing, a)
		}
	}
	if last := o.ledger.incompleteArchitecture(head, scope); last != nil && !slices.ContainsFunc(doc.PullRequests[pr].Architectures, func(r displayRecord[time.Time]) bool {
		return r.Value.Equal(last.Started)
	}) {
		missing = append(missing, *last)
	}
	if len(missing) > 0 {
		return s.recordArchitecture(ctx, nil, o.issue.Number, pr, missing...)
	}
	return nil
}

func (s *Kindling) rekeyLegacyClosing(ctx context.Context, n int, old display, c completion) error {
	if old.ID == 0 {
		// The legacy POST may have landed without recording its address.
		comments, err := s.gh.Comments(ctx, n)
		if err != nil {
			return err
		}
		expected := old.text()
		i := slices.IndexFunc(comments, func(comment github.Comment) bool {
			return s.trusts(comment.User.Login) && comment.Body == expected
		})
		if i >= 0 {
			old.setAddress(comments[i])
		}
	}
	old.Marker, old.Pending = keyMarker(kindClosing, c.key()), true
	// Save the new key with the old address so publication retries edit the
	// same comment even across a restart.
	return s.store.edit(n, func(d *issueDocument) { d.Closing = &old })
}

func (s *Kindling) publishClosing(ctx context.Context, n int, body string, moved *Closing, c *completion) error {
	var marker string
	var pending *pendingCompletion
	if c == nil {
		var err error
		marker, err = encodeMarker(kindClosing, Closing{})
		if err != nil {
			return err
		}
	} else {
		count, err := s.reopenCount(ctx, n)
		if err != nil {
			return err
		}
		pending = &pendingCompletion{completion: *c, Reopened: count}
		marker = keyMarker(kindClosing, c.key())
	}
	if moved != nil {
		if len(body)+len(marker)+len("\n\n\n") > maxCommentBody {
			return refusal("The closing account exceeds GitHub's comment limit.")
		}
	}
	var expected string
	if err := s.recordDisplay(ctx, n, func(d *issueDocument) {
		d.MovedRequirements = moved
		d.Completing = pending
		if d.Closing != nil && d.Closing.Marker != marker {
			d.Closing = nil
		}
		setDisplay(&d.Closing, n, marker, body)
		expected = d.Closing.text()
	}); err != nil || moved == nil {
		return err
	}
	// Confirm the account is visible before releasing the obsolete issue's
	// dependants. The display's key recovers a post with a lost response.
	comments, err := s.gh.Comments(ctx, n)
	if err == nil && !slices.ContainsFunc(comments, func(c github.Comment) bool {
		return s.trusts(c.User.Login) && c.Body == expected
	}) {
		return fmt.Errorf("closing account for #%d is not visible yet", n)
	}
	return err
}
