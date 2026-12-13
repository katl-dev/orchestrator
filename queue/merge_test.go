package queue

import "testing"

// Each setting must independently hold a queue entry even if the other
// settings and the head's evidence are correct.
func TestEveryQueueSettingIsRequired(t *testing.T) {
	pr := PullRequest{State: "OPEN", Base: "main", Head: "reviewed", Title: "Title", Body: "Body"}
	text := Text{PR: 24, Title: pr.Title, Body: pr.Body}
	settings := Settings{TargetBranch: "main", HasQueue: true, MergeMethod: "SQUASH", SquashTitle: "PR_TITLE", SquashMessage: "PR_BODY"}
	for _, test := range []struct {
		want   SettingMismatch
		change func(*Settings, string)
	}{
		{SettingMismatch{"merge queue merge_method", "REBASE", "SQUASH"}, func(s *Settings, value string) { s.MergeMethod = value }},
		{SettingMismatch{"squash_merge_commit_title", "COMMIT_OR_PR_TITLE", "PR_TITLE"}, func(s *Settings, value string) { s.SquashTitle = value }},
		{SettingMismatch{"squash_merge_commit_message", "BLANK", "PR_BODY"}, func(s *Settings, value string) { s.SquashMessage = value }},
	} {
		t.Run(test.want.Name, func(t *testing.T) {
			changed := settings
			test.change(&changed, test.want.Actual)
			action, wrong := Decide(pr, changed, text.PR, pr.Head, text, false)
			if action != WrongSettings || len(wrong) != 1 || wrong[0] != test.want {
				t.Fatalf("action %v, mismatches %v, want %v", action, wrong, test.want)
			}
		})
	}
}
