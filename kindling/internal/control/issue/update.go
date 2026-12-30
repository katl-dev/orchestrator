package issue

import "github.com/katl-dev/orchestrator/kindling/internal/control/ledger"

// Update is what a job decided, as a change to its issue's document. Apply
// runs inside a store transaction, so it does no I/O. An error means that the
// document no longer supports the change, and nothing is stored.
type Update interface {
	Apply(n int, d *Document) error
}

// Completed stores attempts that produced no other record.
type Completed []ledger.Attempt

func (c Completed) Apply(n int, d *Document) error {
	for _, a := range c {
		d.CompleteAttempt(n, a)
	}
	return nil
}
