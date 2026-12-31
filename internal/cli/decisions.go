package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
)

func (c *Client) decide(ctx context.Context, args []string) int {
	switch len(args) {
	case 0:
		page, err := c.api.ListDecisions(ctx, &apiv1.ListDecisionsRequest{})
		if err != nil {
			return c.callError(err)
		}
		for _, decision := range page.GetDecisions() {
			if decision.GetAnswerable() {
				if err := c.showDecision(decision); err != nil {
					return c.outputStatus(err)
				}
			}
		}
	case 1:
		decision, err := c.api.GetDecision(ctx, &apiv1.GetDecisionRequest{Id: args[0]})
		if err != nil {
			return c.callError(err)
		}
		return c.outputStatus(c.showDecision(decision))
	default:
		decision, err := c.api.AnswerDecision(ctx, &apiv1.AnswerDecisionRequest{Id: args[0], Choice: args[1]})
		if err != nil {
			return c.callError(err)
		}
		_, err = fmt.Fprintf(c.stdout, "Answered %s with %s. The control plane posts it on %s.\n",
			printable(decision.GetId()), printable(decision.GetAnswer()), printable(decision.GetUrl()))
		return c.outputStatus(err)
	}
	return 0
}

func (c *Client) showDecision(d *apiv1.Decision) error {
	_, err := fmt.Fprintf(c.stdout, "%s (#%d, %s)\nDeadline: %s\nOptions: %s\nDefault: %s\n%s\n",
		printable(d.GetId()), d.GetTarget(), printable(d.GetRule()), d.GetDeadline().AsTime().Format(time.RFC3339),
		printable(strings.Join(d.GetOptions(), ", ")), printable(d.GetDefaultOption()), printable(d.GetText()))
	if err == nil && d.GetAnswer() != "" {
		_, err = fmt.Fprintf(c.stdout, "Answer: %s (%s)\n", printable(d.GetAnswer()), printable(d.GetAnsweredBy()))
	}
	return err
}

func (c *Client) approve(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return c.listEscalations(ctx)
	}

	id := args[0]
	approval, approvalErr := c.api.GetApproval(ctx, &apiv1.GetApprovalRequest{Id: id})
	if approvalErr != nil && status.Code(approvalErr) != codes.NotFound {
		return c.callError(approvalErr)
	}

	// The two record kinds have separate namespaces. Check both even when
	// the Approval exists so a shared ID cannot direct the maintainer to it.
	decision, decisionErr := c.api.GetDecision(ctx, &apiv1.GetDecisionRequest{Id: id})
	if decisionErr != nil && status.Code(decisionErr) != codes.NotFound {
		return c.callError(decisionErr)
	}
	switch {
	case approval != nil && decision != nil:
		return c.callError(status.Errorf(codes.FailedPrecondition, "ID %q names both an Approval and a Decision", id))
	case approval != nil:
		if len(args) == 2 {
			if approval.GetOpen() {
				_, _ = fmt.Fprintf(c.stderr, "%s offers no choice; answer it as the statement on %s says: it names each action-needed label to remove\n",
					printable(approval.GetId()), printable(approval.GetUrl()))
			} else {
				_, _ = fmt.Fprintf(c.stderr, "%s offers no choice (%s). See %s\n",
					printable(approval.GetId()), printable(approval.GetPhase()), printable(approval.GetUrl()))
			}
			return 1
		}
		return c.outputStatus(c.showApproval(approval))
	case decisionErr != nil:
		return c.callError(decisionErr)
	case !decision.GetEscalated():
		return c.callError(status.Error(codes.FailedPrecondition, "decision is not escalated"))
	case len(args) == 2:
		recorded, err := c.api.RecordChoice(ctx, &apiv1.RecordChoiceRequest{DecisionId: id, Choice: args[1]})
		if err != nil {
			return c.callError(err)
		}
		_, err = fmt.Fprintf(c.stdout, "Recorded %s for %s. Remove the action-needed label on %s to release it.\n",
			printable(recorded.GetChoice()), printable(recorded.GetId()), printable(recorded.GetUrl()))
		return c.outputStatus(err)
	default:
		return c.outputStatus(c.showEscalation(decision))
	}
}

func (c *Client) listEscalations(ctx context.Context) int {
	approvals, err := c.api.ListApprovals(ctx, &apiv1.ListApprovalsRequest{})
	if err != nil {
		return c.callError(err)
	}
	decisions, err := c.api.ListDecisions(ctx, &apiv1.ListDecisionsRequest{})
	if err != nil {
		return c.callError(err)
	}

	for _, approval := range approvals.GetApprovals() {
		if approval.GetOpen() {
			if _, err := fmt.Fprintln(c.stdout, printable(approval.GetId())); err != nil {
				return c.outputStatus(err)
			}
			if err := c.showApproval(approval); err != nil {
				return c.outputStatus(err)
			}
		}
	}
	for _, decision := range decisions.GetDecisions() {
		if decision.GetEscalated() {
			if _, err := fmt.Fprintln(c.stdout, printable(decision.GetId())); err != nil {
				return c.outputStatus(err)
			}
			if err := c.showEscalation(decision); err != nil {
				return c.outputStatus(err)
			}
		}
	}
	return 0
}

func (c *Client) showApproval(a *apiv1.Approval) error {
	quote := strings.ReplaceAll(printable(a.GetQuote()), "\n", "\n    ")
	link := "Issue: " + printable(a.GetUrl())
	if a.GetOpen() {
		link = "Answer on: " + printable(a.GetUrl()) + " (the statement there names each action-needed label to remove to approve)"
	}
	_, err := fmt.Fprintf(c.stdout, "Authorises: %s\nRequested by: %s\nEvidence:\n    %s\n%s\n",
		printable(a.GetAuthorises()), printable(a.GetRequester()), quote, link)
	return err
}

func (c *Client) showEscalation(d *apiv1.Decision) error {
	_, err := fmt.Fprintf(c.stdout, "%s\nOptions: %s\nRecommended: %s\nReason: %s\n",
		printable(d.GetText()), printable(strings.Join(d.GetOptions(), ", ")),
		printable(d.GetDefaultOption()), printable(d.GetReason()))
	if err != nil {
		return err
	}
	if d.GetChoice() != "" {
		if _, err := fmt.Fprintf(c.stdout, "Recorded choice: %s\n", printable(d.GetChoice())); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(c.stdout, "Answer on: %s\n", printable(d.GetUrl()))
	return err
}
