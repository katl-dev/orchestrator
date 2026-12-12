package runner

import (
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/roles"
)

// turnClock accounts for one turn. Only the union of the holds counts as
// request time, and once that budget is spent, all time counts as runtime.
type turnClock struct {
	mu           sync.Mutex
	limits       roles.Limits
	last, wakeAt time.Time
	timer        *time.Timer
	elapsed      turnTiming
	holds        int
	ended        bool
	expired      chan struct{}
	requestSpent chan struct{}
}

type turnTiming struct {
	runtime, requestTime time.Duration
	limitReached         bool // The enforcer observed an active unit at expiry.
}

type turnHold struct {
	clock    *turnClock
	spent    <-chan struct{}
	released bool // Guarded by the clock's mutex.
}

func newTurnClock(limits roles.Limits) *turnClock {
	c := &turnClock{
		limits: limits, last: time.Now(),
		expired: make(chan struct{}), requestSpent: make(chan struct{}),
	}
	c.mu.Lock()
	c.arm()
	c.mu.Unlock()
	return c
}

func (c *turnClock) pause() *turnHold {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.advance(time.Now())
	if c.ended || c.elapsed.requestTime >= c.limits.RequestRuntime || c.runtimeSpent() {
		return nil
	}
	c.holds++
	c.arm()
	return &turnHold{clock: c, spent: c.requestSpent}
}

func (h *turnHold) remaining() time.Duration {
	c := h.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	c.advance(time.Now())
	return c.limits.RequestRuntime - c.elapsed.requestTime
}

func (h *turnHold) release() {
	c := h.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended || h.released {
		return
	}
	c.advance(time.Now())
	h.released = true
	c.holds--
	c.arm()
}

func (c *turnClock) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.advance(time.Now())
	c.ended = true
	c.arm()
}

func (c *turnClock) markLimitReached() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.elapsed.limitReached = true
}

func (c *turnClock) timing() turnTiming {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.elapsed
}

// advance and arm run with mu held.
func (c *turnClock) advance(now time.Time) {
	if c.ended {
		return
	}
	elapsed := now.Sub(c.last)
	c.last = now
	if remaining := c.limits.RequestRuntime - c.elapsed.requestTime; c.holds > 0 && remaining > 0 {
		paused := min(elapsed, remaining)
		c.elapsed.requestTime += paused
		elapsed -= paused
		if paused == remaining {
			close(c.requestSpent)
		}
	}
	alreadySpent := c.runtimeSpent()
	c.elapsed.runtime += elapsed
	if !alreadySpent && c.runtimeSpent() {
		close(c.expired)
	}
}

func (c *turnClock) runtimeSpent() bool {
	return c.limits.TurnRuntime > 0 && c.elapsed.runtime >= c.limits.TurnRuntime
}

func (c *turnClock) arm() {
	c.wakeAt = time.Time{}
	if !c.ended && !c.runtimeSpent() {
		if remaining := c.limits.RequestRuntime - c.elapsed.requestTime; c.holds > 0 && remaining > 0 {
			c.wakeAt = c.last.Add(remaining)
		} else if c.limits.TurnRuntime > 0 {
			c.wakeAt = c.last.Add(c.limits.TurnRuntime - c.elapsed.runtime)
		}
	}
	if c.wakeAt.IsZero() {
		if c.timer != nil {
			c.timer.Stop()
		}
		return
	}
	if c.timer == nil {
		c.timer = time.AfterFunc(time.Until(c.wakeAt), c.tick)
	} else {
		c.timer.Reset(time.Until(c.wakeAt))
	}
}

func (c *turnClock) tick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	// An earlier timer callback can still be waiting on mu after a transition.
	if c.wakeAt.IsZero() || now.Before(c.wakeAt) {
		return
	}
	c.advance(now)
	c.arm()
}
