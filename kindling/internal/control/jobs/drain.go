package jobs

import (
	"context"
	"errors"
)

type hardContextKey struct{}

var errDrain = errors.New("kindling is draining")

// WorkContext ends on a drain or hard stop. A drain preserves the hard
// context for the agent process and the local steps that save its result.
func WorkContext(hard context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(context.WithValue(hard, hardContextKey{}, hard))
	return ctx, func() { cancel(errDrain) }
}

// HardContext outlives the drain and still ends on the hard stop.
func HardContext(ctx context.Context) context.Context {
	if hard, ok := ctx.Value(hardContextKey{}).(context.Context); ok {
		return hard
	}
	return ctx
}

// Draining reports that the drain cancelled work and the hard stop has yet
// to cancel the steps that save it.
func Draining(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errDrain) && HardContext(ctx).Err() == nil
}
