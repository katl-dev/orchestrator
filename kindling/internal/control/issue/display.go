package issue

import (
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func KeyMarker(kind, key string) string {
	return MarkerPrefix(kind) + "key:" + key + " -->"
}

func (d *Display) SetAddress(c github.Comment) {
	d.ID, d.URL, d.CreatedAt = c.ID, c.HTMLURL, c.CreatedAt
}

func (d Display) Text() string {
	suffix := "\n\n" + d.Marker + "\n"
	body := d.Body
	if limit := MaxCommentBody - len(suffix); len(body) > limit {
		body = TruncateBytes(body, limit-len("…"))
	}
	return body + suffix
}

func SetDisplay(d **Display, destination int, marker, body string) {
	if *d == nil {
		*d = &Display{Destination: destination, Marker: marker, Body: body, Pending: true}
	} else if (*d).Body != body {
		(*d).Body, (*d).Pending = body, true
	}
}

func AddRecord[T any](records *[]DisplayRecord[T], value T, destination int, marker, body string) {
	for _, r := range *records {
		if r.Display.Marker == marker {
			return
		}
	}
	*records = append(*records, DisplayRecord[T]{
		Value:   value,
		Display: Display{Destination: destination, Marker: marker, Body: body, Pending: true},
	})
}

func (d *Document) ShowLedger(n int) {
	SetDisplay(&d.LedgerDisplay, n, KeyMarker(KindLedger, "ledger"), RenderLedger(d.Ledger))
}

func (d *Document) AddAttemptDrafts(n int, a ledger.Attempt, drafts []Draft) {
	value := AttemptDrafts{Started: a.Started, Drafts: drafts}
	AddRecord(&d.Drafts, value, n, KeyMarker(KindDrafts, ledger.TimeKey(a.Started)), RenderDrafts(a.Role, value))
}

func (d *Document) EditPR(n int, edit func(*PullRequestRecords)) {
	if d.PullRequests == nil {
		d.PullRequests = make(map[int]PullRequestRecords)
	}
	pr := d.PullRequests[n]
	edit(&pr)
	d.PullRequests[n] = pr
}

func (p *PullRequestRecords) FindReview(source Review) *DisplayRecord[Review] {
	for i := len(p.Reviews) - 1; i >= 0; i-- {
		record := &p.Reviews[i]
		r := record.Value
		if r.Head == source.Head && r.Risky == source.Risky && r.PlanStarted.Equal(source.PlanStarted) &&
			(source.Started.IsZero() || r.Started.Equal(source.Started)) {
			return record
		}
	}
	return nil
}

func (d *Document) CarryReview(carry PushReview, head, marker string) {
	d.EditPR(carry.PR, func(p *PullRequestRecords) {
		r := carry.Source
		origin, url := r.Head, ""
		if record := p.FindReview(r); record != nil {
			if c := record.Value.Carried; c != nil {
				origin, url = c.Origin, c.URL
			} else {
				url = record.Display.URL
			}
		}

		r.Carried = &CarriedReview{From: r.Head, Note: carry.Note, Origin: origin, URL: url}
		r.Head = head
		AddRecord(&p.Reviews, r, carry.PR, marker, RenderReview(r))
	})
}

func (d *Document) DropNits(pr int, source Review, reason string) {
	d.EditPR(pr, func(p *PullRequestRecords) {
		if record := p.FindReview(source); record != nil {
			record.Value.Nits = ReviewNits{Status: NitDropped, Reason: reason}
			record.Display.Body = RenderReview(record.Value)
			record.Display.Pending = true
		}
	})
}

// TriageDraftKey is the key of a draft that triage filed by its start alone.
func TriageDraftKey(started time.Time) string {
	return fmt.Sprintf("triage-%d", started.UnixNano())
}

// ClosureDraftKey is the filing identity of a closure assessment's draft, which
// its registrations and origin markers hold.
func ClosureDraftKey(started time.Time, key string) string {
	return TriageDraftKey(started) + "-closure-" + key
}
