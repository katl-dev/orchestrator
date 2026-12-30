package issue

import (
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Delivery stages a checked batch, including the author's complete
// decision account, for a leased push of the head its final row names. The
// pass settles that row from the observed branch or PR head, retrying an
// interrupted push if its lease still holds. An unchanged kept PR pushes
// nothing and only needs the durable plan application before its PR edit.
type Delivery struct {
	Batch    []ledger.Attempt
	Final    int    // index of the row that carries the head
	Expected string // the branch's commit the push must replace
	Drafts   []Draft
	Carry    *PushReview
	Open     *PullRequestText // nil when the delivery opens no pull request
	KeptPR   int              // the PR a replacement plan keeps, which must still be open at the head
}

func (t Delivery) Apply(n int, d *Document) error {
	a := t.Batch[t.Final]
	if a.Role == config.RoleDesigner || len(t.Drafts) > 0 {
		d.AddAttemptDrafts(n, a, t.Drafts)
	}
	// Once staged, push recovery owns these records, including on restart.
	for _, rec := range t.Batch {
		d.RemoveRunning(rec.Started)
	}
	start := len(d.Ledger.Attempts)
	d.Ledger.Attempts = append(d.Ledger.Attempts, t.Batch...)
	if a.Unchanged {
		t.Open.Record(&d.Ledger.Attempts[start+t.Final])
		d.ShowLedger(n)
		return nil
	}
	d.Push = &PendingPush{Start: start, End: start + len(t.Batch), Attempt: start + t.Final, Outcome: a.Outcome, Expected: t.Expected, Carry: t.Carry, Open: t.Open}
	d.Ledger.Attempts[d.Push.Attempt].Outcome = ledger.OutcomePushing
	return nil
}

// SettlePush records on issue n whether the staged push reached the branch and
// removes it. A repeat finds no staged push.
func (d *Document) SettlePush(n int, landed bool) {
	p := d.Push
	if p == nil {
		return
	}
	a := &d.Ledger.Attempts[p.Attempt]
	if landed {
		a.Outcome = p.Outcome
		p.Open.Record(a)
		if p.Carry != nil {
			d.CarryReview(*p.Carry, a.Head, KeyMarker(KindReview, ledger.TimeKey(a.Started)))
		}
	} else {
		diagnostic := p.Error
		if diagnostic == "" {
			diagnostic = "no push error was recorded"
		}
		a.Outcome = ledger.OutcomePushFailed
		a.Detail = fmt.Sprintf("Push of %s to %s (expected lease %q) did not land. %s", a.Head, BranchName(n), p.Expected, diagnostic)
		if a.Class().Is(ledger.KindNit) && p.Carry != nil {
			d.DropNits(p.Carry.PR, p.Carry.Source, a.Detail)
		}
		for i := p.Start; i < p.End; i++ {
			if i != p.Attempt {
				// No other row in this batch records a delivered head.
				d.Ledger.Attempts[i].Head = ""
			}
		}
	}
	d.Push = nil
	d.ShowLedger(n)
}

// Record puts the pull request's text on the delivered row, from which a
// later pass can open or edit the pull request.
func (t *PullRequestText) Record(a *ledger.Attempt) {
	if t == nil {
		return
	}
	summary := t.Summary
	a.KeptPRTitle, a.KeptPRSummary = t.Title, &summary
}

// PullRequest is what an author's delivery leaves to open or update once its
// head is on the branch.
type PullRequest struct {
	Text PullRequestText
	Kept KeptPR
}

// KeptPR identifies a pull request whose text is edited only while it is open
// at the checked head. It is zero otherwise.
type KeptPR struct {
	Number int
	Head   string
}

func (t Delivery) PullRequest() (PullRequest, bool) {
	if t.Open == nil {
		return PullRequest{}, false
	}
	pr := PullRequest{Text: *t.Open}
	if t.KeptPR != 0 {
		pr.Kept = KeptPR{Number: t.KeptPR, Head: t.Batch[t.Final].Head}
	}
	return pr, true
}

// Ready marks the request to approve one change. Author is the Started of the
// attempt that wrote the head, which a rebase keeps, and Change identifies the
// diff against the default branch, so a rebase that keeps the diff is not asked
// about again and a head whose diff differs is. Records written before Change
// existed have none, so their pull requests are asked about once more.
type Ready struct {
	PlanStarted time.Time `json:"plan_started,omitzero"`
	Author      time.Time `json:"author"`
	Change      string    `json:"change,omitempty"`
}

func (r Ready) Key() string {
	key := ledger.TimeKey(r.Author)
	if !r.PlanStarted.IsZero() {
		key += ":" + ledger.TimeKey(r.PlanStarted)
	}
	if r.Change != "" {
		key += ":" + r.Change
	}
	return key
}

// Trailer names the issue that a kindling commit or pull request works on.
// "Kindling-Refs" names the source without a GitHub closing keyword. Kindling
// closes the issue after filing the drafts. Changes made by hand use their own
// issue references.
func Trailer(n int) string {
	return fmt.Sprintf("Kindling-Refs: #%d", n)
}

// DeliveryPRBody is the body of kindling's pull request for issue n. The
// trailer and boilerplate refer to the issue without a GitHub closing keyword.
// Kindling closes the issue after filing the drafts. The rules compare an
// observed body with this text, so what writes it must use it.
func DeliveryPRBody(n int, summary string) string {
	return fmt.Sprintf("%s\n\n_Opened by kindling. The ledger of attempts is on the issue. Kindling finishes the issue after the merge, once the issues this change drafts are filed._\n\n%s\n", Neutralise(summary), Trailer(n))
}
