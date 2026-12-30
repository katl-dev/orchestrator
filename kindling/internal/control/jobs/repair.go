package jobs

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// FailedRepair is what a job returns when AskChecked fails. A repair turn that
// could not run has failed its attempt; the loop settles any other error.
func FailedRepair(ctx context.Context, rec ledger.Attempt, err error) (issue.Update, error) {
	if !Stopping(ctx, err) && rec.Outcome == ledger.OutcomeFailed {
		return issue.Completed{rec}, err
	}
	return nil, err
}

// AskChecked asks once and gives a result that read refuses one repair turn.
// read takes the reply into the caller's record and returns what makes the
// result unusable. A second refusal fails rec.
func AskChecked(ctx context.Context, slot Slot, w Work, rec *ledger.Attempt, t Turn, read func(Reply) ([]string, error)) error {
	reply, err := slot.Ask(ctx, w, rec, t)
	if err != nil {
		return err
	}
	problems, err := read(reply)
	if err != nil {
		return err
	}
	return AskRepair(ctx, slot, w, rec, t, "review", reply, problems, read)
}

// AskRepair gives the refused reply to t one correction turn and reads it again.
func AskRepair(ctx context.Context, slot Slot, w Work, rec *ledger.Attempt, t Turn, what string,
	reply Reply, problems []string, read func(Reply) ([]string, error),
) error {
	if len(problems) == 0 {
		return nil
	}
	refused := "result refused"
	if what == "result" {
		refused = "need refused"
	}
	// The requirement judge gets a fresh format repair without resuming even
	// its own session.
	fresh := rec.Role == config.RoleRequirementJudge
	if !fresh && reply.Session == "" {
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, refused+", and the session cannot be resumed to repair it: "+strings.Join(problems, "; ")
		rec.Refused = true
		return nil
	}

	repair := t
	repair.Text, repair.Session = RepairBrief(problems, what), reply.Session
	repair.Fresh = t.Text + "\n\n## Result to repair\n\n" + string(reply.Result) + "\n\n" + repair.Text
	if fresh {
		repair.Text, repair.Session = repair.Fresh, ""
	}
	reply, err := slot.Ask(ctx, w, rec, repair)
	if err != nil {
		if !Stopping(ctx, err) {
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
		}
		return err
	}
	problems, err = read(reply)
	if err == nil && len(problems) > 0 {
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, refused+" again after the repair turn: "+strings.Join(problems, "; ")
		rec.Refused = true
	}
	return err
}

// RepairBrief asks the agent whose result was refused for the whole result
// again.
//
// Deliberate duplication: roles/validate.go renders the same repair
// request. Share it once kindling and the agent layer use the same result validator.
func RepairBrief(problems []string, what string) string {
	var b strings.Builder
	b.WriteString("Your result was refused, for these reasons:\n\n")
	for _, p := range problems {
		fmt.Fprintf(&b, "- %s\n", p)
	}
	fmt.Fprintf(&b, "\nReturn the whole result again with them corrected. Make no other change to your %s.\n", what)
	return b.String()
}
