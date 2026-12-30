package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (s *Kindling) publishInterruptedLedgers(ctx context.Context, pending []int) {
	for _, n := range pending {
		if err := s.publishDisplays(ctx, n, func(doc *issue.Document, visit func(*issue.Display)) {
			if d := doc.LedgerDisplay; d != nil && d.Pending {
				visit(d)
			}
		}); err != nil {
			s.log.Warn("publish interrupted attempts", "issue", n, "err", err)
		}
	}
}

func (s *Kindling) recordDisplay(ctx context.Context, n int, edit func(*issue.Document)) error {
	if err := s.store.Edit(n, edit); err != nil {
		return err
	}
	return s.publishPending(ctx, n)
}

func (s *Kindling) publishPending(ctx context.Context, n int) error {
	return s.publishDisplays(ctx, n, (*issue.Document).Displays)
}

// Hold the issue lock through publication and address recording. A write that
// reached GitHub without recording its address is found by its exact key.
func (s *Kindling) publishDisplays(ctx context.Context, n int, selectDisplays func(*issue.Document, func(*issue.Display))) error {
	defer s.store.Lock(n)()
	doc, err := s.store.Read(n)
	if err != nil {
		return err
	}
	// A staged draft has a display, but only a completed attempt can
	// publish it. Imported addresses remain valid even for older rows.
	waiting := make(map[*issue.Display]bool)
	for i := range doc.Drafts {
		r := &doc.Drafts[i]
		if r.Display.ID == 0 && !slices.ContainsFunc(doc.Ledger.Attempts, func(a issue.Attempt) bool {
			return a.Started.Equal(r.Value.Started) && a.Outcome == issue.OutcomeDone
		}) {
			waiting[&r.Display] = true
		}
	}
	selectDisplays(&doc, func(d *issue.Display) {
		// A duplicate display on another issue can also be settled without an
		// address when that issue has been deleted.
		duplicate := d.Destination != n && strings.HasPrefix(d.Marker, issue.MarkerPrefix(issue.KindDraft))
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
			err = s.store.Save(n, &doc)
		}
	})
	return err
}

func (s *Kindling) publish(ctx context.Context, d *issue.Display) error {
	body := d.Text()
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
	d.SetAddress(posted)
	if i >= 0 && posted.Body != body {
		// A singleton may have a newer desired body than the recovered POST.
		return s.updateDisplay(ctx, d, body)
	}
	d.Pending = false
	return nil
}

func (s *Kindling) updateDisplay(ctx context.Context, d *issue.Display, body string) error {
	if err := s.gh.UpdateComment(ctx, d.ID, body); err != nil && !github.IsNotFound(err) {
		return err
	}
	d.Pending = false
	return nil
}

// addArchitectures shows judgments on the pull request. A repeat finds each by
// its attempt's start-time marker.
func addArchitectures(d *issue.Document, pr int, attempts ...issue.Attempt) {
	d.EditPR(pr, func(p *issue.PullRequestRecords) {
		for _, a := range attempts {
			issue.AddRecord(&p.Architectures, a.Started, pr, issue.KeyMarker(issue.KindArchitecture, issue.TimeKey(a.Started)), renderArchitecture(a))
		}
	})
}

// The ledger can be committed before its PR display. Recover that display
// before taking another step, including on heads with a correctness verdict.
func (s *Kindling) recoverArchitectureRecords(ctx context.Context, o observed, doc issue.Document) error {
	if o.pr == nil || o.designReview() || o.issue.State != "open" {
		return nil
	}
	head, scope, pr := o.pr.Head.SHA, o.planScope(), o.pr.Number
	recorded := map[string]bool{}
	for _, p := range doc.PullRequests {
		for _, r := range p.Architectures {
			recorded[issue.TimeKey(r.Value)] = true
		}
	}
	var missing []issue.Attempt
	for _, a := range o.ledger.Attempts {
		if a.Role != config.RoleArchitecture || (!a.ArchJudgment() && a.Outcome != issue.OutcomeMore && len(a.SpreadCandidates) == 0) ||
			a.Started.IsZero() || recorded[issue.TimeKey(a.Started)] {
			continue
		}
		if a.PR == pr || a.PR == 0 && a.PlanStarted.Equal(scope) && o.ledger.KeptChange(head, a.Head) {
			missing = append(missing, a)
		}
	}
	if last := o.ledger.IncompleteArchitecture(head, scope); last != nil && !slices.ContainsFunc(doc.PullRequests[pr].Architectures, func(r issue.DisplayRecord[time.Time]) bool {
		return r.Value.Equal(last.Started)
	}) {
		missing = append(missing, *last)
	}
	if len(missing) > 0 {
		return s.recordDisplay(ctx, o.issue.Number, func(d *issue.Document) { addArchitectures(d, pr, missing...) })
	}
	return nil
}

func (s *Kindling) rekeyLegacyClosing(ctx context.Context, n int, old issue.Display, c issue.Completion) error {
	if old.ID == 0 {
		// The legacy POST may have landed without recording its address.
		comments, err := s.gh.Comments(ctx, n)
		if err != nil {
			return err
		}
		expected := old.Text()
		i := slices.IndexFunc(comments, func(comment github.Comment) bool {
			return s.trusts(comment.User.Login) && comment.Body == expected
		})
		if i >= 0 {
			old.SetAddress(comments[i])
		}
	}
	old.Marker, old.Pending = issue.KeyMarker(issue.KindClosing, c.Key()), true
	// Save the new key with the old address so publication retries edit the
	// same comment even across a restart.
	return s.store.Edit(n, func(d *issue.Document) { d.Closing = &old })
}

func (s *Kindling) publishClosing(ctx context.Context, n int, body string, moved *issue.Closing, c *issue.Completion) error {
	var marker string
	var pending *issue.PendingCompletion
	if c == nil {
		var err error
		marker, err = encodeMarker(issue.KindClosing, issue.Closing{})
		if err != nil {
			return err
		}
	} else {
		count, err := s.reopenCount(ctx, n)
		if err != nil {
			return err
		}
		pending = &issue.PendingCompletion{Completion: *c, Reopened: count}
		marker = issue.KeyMarker(issue.KindClosing, c.Key())
	}
	if moved != nil {
		if len(body)+len(marker)+len("\n\n\n") > issue.MaxCommentBody {
			return refusal("The closing account exceeds GitHub's comment limit.")
		}
	}
	var expected string
	if err := s.recordDisplay(ctx, n, func(d *issue.Document) {
		d.MovedRequirements = moved
		d.Completing = pending
		if d.Closing != nil && d.Closing.Marker != marker {
			d.Closing = nil
		}
		issue.SetDisplay(&d.Closing, n, marker, body)
		expected = d.Closing.Text()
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
