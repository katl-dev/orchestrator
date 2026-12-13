// Package queue decides when a reviewed head can merge and how its queue entry ended.
package queue

type Action int

const (
	Wait Action = iota
	Enqueue
	MergeDirectly
	WrongSettings
)

type Text struct {
	PR    int    `json:"pr"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

type Settings struct {
	TargetBranch, MergeMethod, SquashTitle, SquashMessage string
	HasQueue                                              bool
}

type PullRequest struct {
	ID, State, Base, Head, Title, Body string
	Draft, Merged, InQueue             bool
	LastRemoval                        RemovalEvent
}

type RemovalEvent struct {
	ID         string `json:"id"`
	Reason     string `json:"reason"`
	ActorLogin string `json:"actor_login,omitempty"`
	ActorID    int64  `json:"actor_id,omitempty"`
	Group      string `json:"group_commit,omitempty"`
}

type SettingMismatch struct {
	Name, Actual, Expected string
}

// Decide takes the head returned by the WorkItem's review and check rules.
func Decide(pr PullRequest, settings Settings, number int, readyHead string, text Text, removed bool) (Action, []SettingMismatch) {
	if removed || !pr.Matches(settings.TargetBranch, readyHead) || pr.InQueue {
		return Wait, nil
	}
	if settings.HasQueue {
		var wrong []SettingMismatch
		for _, setting := range []SettingMismatch{
			{"merge queue merge_method", settings.MergeMethod, "SQUASH"},
			{"squash_merge_commit_title", settings.SquashTitle, "PR_TITLE"},
			{"squash_merge_commit_message", settings.SquashMessage, "PR_BODY"},
		} {
			if setting.Actual != setting.Expected {
				wrong = append(wrong, setting)
			}
		}
		if len(wrong) != 0 {
			return WrongSettings, wrong
		}
	}
	if text.PR != number || pr.Title != text.Title || pr.Body != text.Body {
		return Wait, nil
	}
	if settings.HasQueue {
		return Enqueue, nil
	}
	return MergeDirectly, nil
}

// Matches reports whether the open PR still points at the reviewed head and target.
func (pr PullRequest) Matches(branch, head string) bool {
	return pr.State == "OPEN" && !pr.Merged && !pr.Draft && branch != "" && pr.Base == branch && head != "" && pr.Head == head
}

type Outcome int

const (
	Pending Outcome = iota
	Queued
	Merged
	Removed
)

// Observe classifies a recorded entry against the removal ID seen before entry.
func Observe(pr PullRequest, baseline string) (Outcome, RemovalEvent) {
	switch {
	case pr.Merged || pr.State == "MERGED":
		return Merged, RemovalEvent{}
	case pr.InQueue:
		return Queued, RemovalEvent{}
	case pr.LastRemoval.ID != "" && pr.LastRemoval.ID != baseline && pr.LastRemoval.Reason != "merged":
		return Removed, pr.LastRemoval
	default:
		return Pending, RemovalEvent{}
	}
}
