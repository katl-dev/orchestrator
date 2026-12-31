package cli

import (
	"context"
	"flag"
	"fmt"
	"time"

	"google.golang.org/grpc/status"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
)

func (c *Client) logs(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("seter logs", flag.ContinueOnError)
	flags.SetOutput(c.stderr)
	interval := flags.Duration("interval", 2*time.Second, "time between event polls")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 1 || *interval <= 0 {
		return c.usage("seter logs [--interval 2s] <attempt>")
	}

	attempt := &apiv1.GetAttemptRequest{Id: flags.Arg(0)}
	if _, err := c.api.GetAttempt(ctx, attempt); err != nil {
		return c.callError(err)
	}

	const pageSize = 100
	query := &apiv1.ListEventsRequest{Kind: string(controlplane.Attempt), ResourceId: attempt.Id, Limit: pageSize}
	finishing := false
	for {
		page, err := c.api.ListEvents(ctx, query)
		if err != nil {
			return c.callError(err)
		}
		for _, event := range page.GetEvents() {
			_, err := fmt.Fprintf(c.stdout, "%s %s -> %s %s\n", event.GetRecordedAt().AsTime().Format(time.RFC3339),
				printable(event.GetFrom()), printable(event.GetTo()), printable(event.GetCause()))
			if err != nil {
				return c.outputStatus(err)
			}
		}
		query.After = page.GetNextAfter()
		if len(page.GetEvents()) == pageSize {
			continue
		}
		if finishing {
			return 0
		}

		record, err := c.api.GetAttempt(ctx, attempt)
		if err != nil {
			return c.callError(err)
		}
		switch measures.State(record.GetState()) {
		case measures.StateSettled, measures.StateExpired:
			// The terminal transition can commit after the last page was read.
			// Drain the cursor once more after observing that state.
			finishing = true
			continue
		}

		timer := time.NewTimer(*interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return c.callError(status.FromContextError(ctx.Err()).Err())
		case <-timer.C:
		}
	}
}
