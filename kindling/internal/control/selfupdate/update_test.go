package selfupdate

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The build must inherit cancellation and keep its own timeout.
func TestBuildUsesWorkContextAndTimeout(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	u := &Updater{Builder: func(ctx context.Context, _ string) (string, error) {
		if deadline, ok := ctx.Deadline(); !ok || deadline.After(time.Now().Add(updateTimeout)) {
			t.Errorf("unexpected build deadline %v (set = %t)", deadline, ok)
		}
		cancel()
		return "", ctx.Err()
	}}
	if _, err := u.Build(parent, "head"); !errors.Is(err, context.Canceled) {
		t.Errorf("build returned %v, want cancellation", err)
	}
}
