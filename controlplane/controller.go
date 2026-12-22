package controlplane

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"k8s.io/client-go/util/workqueue"
)

// Controller runs one worker for a resource kind.
type Controller struct {
	store     *Store
	kind      Kind
	interval  time.Duration
	reconcile func(context.Context, Key) (time.Duration, error)
	queue     workqueue.TypedRateLimitingInterface[Key]
}

// NewController creates a controller whose reconcile function takes at most one
// step. A positive duration requests a later check. An error requests a retry
// with backoff.
func NewController(store *Store, kind Kind, interval time.Duration, reconcile func(context.Context, Key) (time.Duration, error)) (*Controller, error) {
	if store == nil || !kind.valid() || interval <= 0 || reconcile == nil {
		return nil, fmt.Errorf("invalid controller configuration for %q", kind)
	}
	return &Controller{
		store:     store,
		kind:      kind,
		interval:  interval,
		reconcile: reconcile,
		queue:     workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[Key]()),
	}, nil
}

// Sooner keeps the earliest positive polling delay. The current delay must be
// zero or positive. A zero or negative next delay requests no poll, so plain
// min would let zero win over a positive interval.
func Sooner(current, next time.Duration) time.Duration {
	if next > 0 && (current == 0 || next < current) {
		return next
	}
	return current
}

// Enqueue schedules a key affected by a webhook, runner event or store write.
// Event sources may enqueue before the resource exists in the store.
func (c *Controller) Enqueue(key Key) {
	if key.Kind == c.kind && key.ID != "" {
		c.queue.Add(key)
	}
}

// Run subscribes to store writes and reconciles until ctx is canceled.
// Each controller instance is run once.
func (c *Controller) Run(ctx context.Context) {
	unsubscribe := c.store.Subscribe(c.Enqueue)
	defer unsubscribe()

	// Subscribe before the startup scan so concurrent commits are covered by
	// the scan, the subscription, or both. The queue coalesces pending keys.
	c.resync(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer c.queue.ShutDown()
		ticker := time.NewTicker(c.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.resync(ctx)
			}
		}
	}()

	for ctx.Err() == nil && c.process(ctx) {
	}
	<-done
}

func (c *Controller) resync(ctx context.Context) {
	keys, err := c.store.resyncKeys(ctx, c.kind)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("resync resources", "kind", c.kind, "error", err)
		}
		return
	}
	for _, key := range keys {
		c.Enqueue(key)
	}
}

func (c *Controller) process(ctx context.Context) bool {
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)
	if ctx.Err() != nil {
		return false
	}

	after, err := c.reconcile(ctx, key)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("reconcile resource", "kind", key.Kind, "id", key.ID, "error", err)
			c.queue.AddRateLimited(key)
		}
		return true
	}
	c.queue.Forget(key)
	if after > 0 && ctx.Err() == nil {
		c.queue.AddAfter(key, after)
	}
	return true
}
