package selfupdate

import (
	"context"
	"testing"
	"time"
)

// Reject dropping the lifecycle signal, timeout, parent, or caller cancellation.
func TestUpdateContext(t *testing.T) {
	assertCanceled := func(t *testing.T, ctx context.Context) {
		t.Helper()
		select {
		case <-ctx.Done():
			if err := ctx.Err(); err != context.Canceled {
				t.Fatalf("context error = %v, want %v", err, context.Canceled)
			}
		case <-time.After(time.Second):
			t.Fatal("context was not canceled")
		}
	}

	t.Run("lifecycle signal", func(t *testing.T) {
		done := make(chan struct{})
		ctx, cancel := updateContext(context.Background(), done)
		defer cancel()
		close(done)
		assertCanceled(t, ctx)
	})

	t.Run("timeout and parent", func(t *testing.T) {
		parent, cancelParent := context.WithCancel(context.Background())
		defer cancelParent()
		ctx, cancel := updateContext(parent, make(chan struct{}))
		defer cancel()
		latest := time.Now().Add(updateTimeout)
		if deadline, ok := ctx.Deadline(); !ok || deadline.After(latest) {
			t.Fatalf("deadline = %v (present %t), want a deadline by %v", deadline, ok, latest)
		}
		cancelParent()
		assertCanceled(t, ctx)
	})

	t.Run("caller cancellation", func(t *testing.T) {
		ctx, cancel := updateContext(context.Background(), make(chan struct{}))
		cancel()
		assertCanceled(t, ctx)
	})
}
