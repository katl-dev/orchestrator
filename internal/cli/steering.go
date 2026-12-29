package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/issues"
)

const (
	scopeUsage = "seter scope <issue> <milestone>"
	pauseUsage = "seter pause [release]"
)

// SteeringUsage returns the syntax for an invalid steering invocation, so main
// can display it before looking up API credentials.
func SteeringUsage(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case "scope":
		if scopeRequest(args[1:]) == nil {
			return scopeUsage
		}
	case "pause":
		if pauseTarget(args[1:]) == apiv1.PauseTarget_PAUSE_TARGET_UNSPECIFIED {
			return pauseUsage
		}
	}
	return ""
}

func scopeRequest(args []string) *apiv1.SetScopeRequest {
	if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
		return nil
	}
	number, err := strconv.ParseInt(args[0], 10, 32)
	if err != nil || number < 1 {
		return nil
	}
	return &apiv1.SetScopeRequest{Number: int32(number), MilestoneTitle: args[1]}
}

func pauseTarget(args []string) apiv1.PauseTarget {
	switch {
	case len(args) == 0:
		return apiv1.PauseTarget_PAUSE_TARGET_NEW_WORK
	case len(args) == 1 && args[0] == "release":
		return apiv1.PauseTarget_PAUSE_TARGET_RELEASE
	default:
		return apiv1.PauseTarget_PAUSE_TARGET_UNSPECIFIED
	}
}

func (c *Client) scope(ctx context.Context, args []string) int {
	req := scopeRequest(args)
	if req == nil {
		return c.usage(scopeUsage)
	}
	response, err := c.api.SetScope(ctx, req)
	if err != nil {
		return c.callError(err)
	}
	_, err = fmt.Fprintf(c.stdout, "Issue #%d is in milestone %q (%s)\n", response.GetNumber(), req.GetMilestoneTitle(), printable(response.GetUrl()))
	return c.outputStatus(err)
}

func (c *Client) pause(ctx context.Context, args []string) int {
	target := pauseTarget(args)
	if target == apiv1.PauseTarget_PAUSE_TARGET_UNSPECIFIED {
		return c.usage(pauseUsage)
	}
	response, err := c.api.Pause(ctx, &apiv1.PauseRequest{Target: target})
	if err != nil {
		return c.callError(err)
	}
	subject := "new work"
	if target == apiv1.PauseTarget_PAUSE_TARGET_RELEASE {
		subject = "the release"
	}
	_, err = fmt.Fprintf(c.stdout, "Paused %s at %s. Remove %s there to resume.\n",
		subject, printable(response.GetUrl()), issues.ActionNeededLabel)
	return c.outputStatus(err)
}
