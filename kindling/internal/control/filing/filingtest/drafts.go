// Package filingtest holds drafts for tests of filing and of what files through
// it. No two of them share words, so none matches another.
package filingtest

import "github.com/katl-dev/orchestrator/kindling/internal/control/issue"

// FormBody is a draft body in the form a task takes.
func FormBody(what, done string) string {
	return what + "\n\n**Done when:** " + done + "\n\n**Design:** docs/design/issues.md\n"
}

func LeaseDraft() issue.Draft {
	return issue.Draft{
		Key:   "lease-parser",
		Title: "Parse the lease file",
		Kind:  issue.DraftTask,
		Body:  FormBody("Read leases from disk and reject malformed entries before scheduling.", "the lease parser rejects a truncated entry."),
	}
}

func TableDraft() issue.Draft {
	return issue.Draft{
		Key:   "status-table",
		Title: "Render the status table",
		Kind:  issue.DraftTask,
		Body:  FormBody("Print attempts as columns in the terminal with a width limit.", "the table fits eighty columns."),
	}
}

func BudgetDraft() issue.Draft {
	return issue.Draft{
		Key:   "retry-budget",
		Title: "Bound the retry budget",
		Kind:  issue.DraftTask,
		Body:  FormBody("Stop retrying a failed upload once the budget is spent.", "an exhausted budget ends the retries."),
	}
}

// SchedulerEpic is an epic draft under epic 20.
func SchedulerEpic() issue.Draft {
	return issue.Draft{Key: "scheduler", Title: "Deliver the scheduler rewrite", Kind: issue.DraftEpic, Parent: 20, Body: FormBody("Rewrite the scheduler so every slot is accounted for.", "every slot is accounted for.")}
}

// UnderEpic puts d under the epic drafted first in its batch.
func UnderEpic(d issue.Draft) issue.Draft {
	d.ParentDraft = 1
	return d
}
