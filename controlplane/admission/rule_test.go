package admission

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
)

const (
	appID      = int64(1)
	maintainer = int64(2)
	outsider   = int64(3)
	ready      = "ready"
)

var (
	base   = time.Date(2026, 7, 2, 9, 0, 0, 0, time.UTC)
	trusts = trust{app: appID, maintainers: []int64{maintainer}}
)

func user(id int64) github.Actor { return github.Actor{ID: id} }

func edit(id int64, at time.Duration) github.Attribution {
	return github.Attribution{Actor: user(id), At: base.Add(at)}
}

func labelled(id int64, at time.Duration) map[string]github.Attribution {
	return map[string]github.Attribution{ready: edit(id, at)}
}

// Each case names the wrong implementation it rejects.
func issueAdmitted(issue github.Issue, t trust, readyLabel string) bool {
	authorship, readiness := ordinaryIssueAdmission(issue, t, readyLabel)
	return authorship || readiness.Name != ""
}

func TestIssueAdmitted(t *testing.T) {
	tests := []struct {
		name  string
		issue github.Issue
		trust trust
		label string
		want  bool
	}{
		{"maintainer's own issue", github.Issue{Author: user(maintainer), CreatedAt: base}, trusts, ready, true},
		{"the App's own issue", github.Issue{Author: user(appID), CreatedAt: base}, trusts, ready, true},
		{"outsider's issue with no label", github.Issue{Author: user(outsider), CreatedAt: base}, trusts, ready, false},
		{
			// Rejects checking the author only.
			"trusted author, outsider edited the body",
			github.Issue{Author: user(maintainer), CreatedAt: base, BodyEdit: edit(outsider, time.Minute)},
			trusts,
			ready,
			false,
		},
		{
			"trusted author, the App edited the body",
			github.Issue{Author: user(maintainer), CreatedAt: base, BodyEdit: edit(appID, time.Minute)},
			trusts,
			ready,
			true,
		},
		{
			// Rejects reading the body editor for the title: the body is untouched.
			"trusted author, outsider renamed the title",
			github.Issue{Author: user(maintainer), CreatedAt: base, TitleEdit: edit(outsider, time.Minute)},
			trusts,
			ready,
			false,
		},
		{
			// Rejects reading the title's rename for the body.
			"trusted rename does not cover an outsider's body edit",
			github.Issue{
				Author:    user(maintainer),
				CreatedAt: base,
				TitleEdit: edit(maintainer, time.Minute),
				BodyEdit:  edit(outsider, 2*time.Minute),
			},
			trusts,
			ready,
			false,
		},
		{
			"edit time set and editor null",
			github.Issue{
				Author:    user(maintainer),
				CreatedAt: base,
				BodyEdit:  github.Attribution{At: base.Add(time.Minute)},
			},
			trusts,
			ready,
			false,
		},
		{
			"rename by an unknown actor",
			github.Issue{
				Author:    user(maintainer),
				CreatedAt: base,
				TitleEdit: github.Attribution{At: base.Add(time.Minute)},
			},
			trusts,
			ready,
			false,
		},
		{"null author", github.Issue{CreatedAt: base}, trusts, ready, false},
		{
			// Rejects crediting an edit with no time to the author.
			"outsider edited the body and its time is unknown",
			github.Issue{Author: user(maintainer), CreatedAt: base, BodyEdit: github.Attribution{Actor: user(outsider)}},
			trusts,
			ready,
			false,
		},
		{
			"outsider renamed the title and its time is unknown",
			github.Issue{Author: user(maintainer), CreatedAt: base, TitleEdit: github.Attribution{Actor: user(outsider)}},
			trusts,
			ready,
			false,
		},
		{
			"maintainer edited the body and its time is unknown",
			github.Issue{Author: user(maintainer), CreatedAt: base, BodyEdit: github.Attribution{Actor: user(maintainer)}},
			trusts,
			ready,
			true,
		},
		{
			// Rejects reading an edit with no time as the creation time, which
			// would let a later label look as if it followed the edit.
			"label cannot vouch past an edit whose time is unknown",
			github.Issue{
				Author:    user(outsider),
				CreatedAt: base,
				BodyEdit:  github.Attribution{Actor: user(outsider)},
				Labels:    labelled(maintainer, time.Minute),
			},
			trusts,
			ready,
			false,
		},
		{
			"a trusted account that is removed from the list",
			github.Issue{Author: user(maintainer), CreatedAt: base},
			trust{app: appID},
			ready,
			false,
		},
		{
			"maintainer's label after an outsider's issue",
			github.Issue{Author: user(outsider), CreatedAt: base, Labels: labelled(maintainer, time.Minute)},
			trusts,
			ready,
			true,
		},
		{
			"label vouches although the author is unknown",
			github.Issue{CreatedAt: base, Labels: labelled(maintainer, time.Minute)},
			trusts,
			ready,
			true,
		},
		{
			// A label cannot vouch for text it did not see.
			"label before the body edit",
			github.Issue{
				Author:    user(outsider),
				CreatedAt: base,
				BodyEdit:  edit(outsider, 2*time.Minute),
				Labels:    labelled(maintainer, time.Minute),
			},
			trusts,
			ready,
			false,
		},
		{
			"label before the rename",
			github.Issue{
				Author:    user(outsider),
				CreatedAt: base,
				TitleEdit: edit(outsider, 2*time.Minute),
				Labels:    labelled(maintainer, time.Minute),
			},
			trusts,
			ready,
			false,
		},
		{
			// Rejects a >= comparison.
			"label at the same time as the body edit",
			github.Issue{
				Author:    user(outsider),
				CreatedAt: base,
				BodyEdit:  edit(outsider, time.Minute),
				Labels:    labelled(maintainer, time.Minute),
			},
			trusts,
			ready,
			false,
		},
		{
			"label at the same time as the rename",
			github.Issue{
				Author:    user(outsider),
				CreatedAt: base,
				TitleEdit: edit(outsider, time.Minute),
				Labels:    labelled(maintainer, time.Minute),
			},
			trusts,
			ready,
			false,
		},
		{
			"label one second after the body edit",
			github.Issue{
				Author:    user(outsider),
				CreatedAt: base,
				BodyEdit:  edit(outsider, time.Minute),
				Labels:    labelled(maintainer, time.Minute+time.Second),
			},
			trusts,
			ready,
			true,
		},
		{
			"label at the time the issue was created",
			github.Issue{Author: user(outsider), CreatedAt: base, Labels: labelled(maintainer, 0)},
			trusts,
			ready,
			false,
		},
		{
			// Rejects admitting a label the App applied.
			"the App's label, the App on the list",
			github.Issue{Author: user(outsider), CreatedAt: base, Labels: labelled(appID, time.Minute)},
			trust{app: appID, maintainers: []int64{appID, maintainer}},
			ready,
			false,
		},
		{
			"an outsider's label",
			github.Issue{Author: user(outsider), CreatedAt: base, Labels: labelled(outsider, time.Minute)},
			trusts,
			ready,
			false,
		},
		{
			"label by a deleted account",
			github.Issue{Author: user(outsider), CreatedAt: base, Labels: labelled(0, time.Minute)},
			trusts,
			ready,
			false,
		},
		{
			"label whose event was not found",
			github.Issue{Author: user(outsider), CreatedAt: base, Labels: map[string]github.Attribution{ready: {}}},
			trusts,
			ready,
			false,
		},
		{
			"another label",
			github.Issue{
				Author:    user(outsider),
				CreatedAt: base,
				Labels:    map[string]github.Attribution{"other": edit(maintainer, time.Minute)},
			},
			trusts,
			ready,
			false,
		},
		{
			"no readiness label configured",
			github.Issue{Author: user(outsider), CreatedAt: base, Labels: map[string]github.Attribution{"": edit(maintainer, time.Minute)}},
			trusts,
			"",
			false,
		},
		{
			"creation time unknown",
			github.Issue{Author: user(outsider), Labels: labelled(maintainer, time.Minute)},
			trusts,
			ready,
			false,
		},
		{
			// The edit time is known, so the unknown creation time is not needed for the body;
			// the title's is.
			"title time unknown",
			github.Issue{
				Author:   user(outsider),
				BodyEdit: edit(outsider, time.Minute),
				Labels:   labelled(maintainer, 2*time.Minute),
			},
			trusts,
			ready,
			false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := issueAdmitted(test.issue, test.trust, test.label); got != test.want {
				t.Errorf("issueAdmitted = %t, want %t", got, test.want)
			}
		})
	}
}

// The gate for further attempts reads this each time it reconciles, so an
// outsider's edit of a vouched issue withdraws admission until the maintainer
// applies the label again.
func TestVouchedIssueEditedByOutsiderIsWithdrawnUntilRelabelled(t *testing.T) {
	issue := github.Issue{Author: user(outsider), CreatedAt: base, Labels: labelled(maintainer, time.Minute)}
	if !issueAdmitted(issue, trusts, ready) {
		t.Fatal("vouched issue is not admitted")
	}
	issue.BodyEdit = edit(outsider, 2*time.Minute)
	if issueAdmitted(issue, trusts, ready) {
		t.Fatal("vouched issue is still admitted after an outsider's edit")
	}
	issue.Labels = labelled(maintainer, 3*time.Minute)
	if !issueAdmitted(issue, trusts, ready) {
		t.Fatal("label applied again does not vouch for the edited text")
	}
}

func TestCommentAdmitted(t *testing.T) {
	tests := []struct {
		name    string
		comment github.Comment
		want    bool
	}{
		{"maintainer's comment", github.Comment{Author: user(maintainer), CreatedAt: base}, true},
		{"maintainer's comment edited by the App", github.Comment{Author: user(maintainer), Edit: edit(appID, time.Minute)}, true},
		{"outsider's comment", github.Comment{Author: user(outsider), CreatedAt: base}, false},
		{
			// Rejects checking the author only.
			"maintainer's comment edited by an outsider",
			github.Comment{Author: user(maintainer), Edit: edit(outsider, time.Minute)},
			false,
		},
		{
			// Rejects letting the last writer's trust stand in for the author's.
			"outsider's comment edited by the maintainer",
			github.Comment{Author: user(outsider), Edit: edit(maintainer, time.Minute)},
			false,
		},
		{"null author", github.Comment{CreatedAt: base}, false},
		{
			// Rejects crediting an edit with no time to the author.
			"maintainer's comment edited by an outsider at an unknown time",
			github.Comment{Author: user(maintainer), CreatedAt: base, Edit: github.Attribution{Actor: user(outsider)}},
			false,
		},
		{
			"edit time set and editor null",
			github.Comment{Author: user(maintainer), Edit: github.Attribution{At: base.Add(time.Minute)}},
			false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := commentAdmitted(test.comment, trusts); got != test.want {
				t.Errorf("commentAdmitted = %t, want %t", got, test.want)
			}
		})
	}
}

func TestPRAdmitted(t *testing.T) {
	opened := github.PR{Author: user(appID), Title: "Add admission", Body: "Closes #67"}
	tests := []struct {
		name        string
		pr          github.PR
		app         int64
		title, body string
		want        bool
	}{
		{"opened by the App with its text", opened, appID, "Add admission", "Closes #67", true},
		{"one byte differs in the title", opened, appID, "Add admissioN", "Closes #67", false},
		{"one byte differs in the body", opened, appID, "Add admission", "Closes #68", false},
		{"text edited since it was recorded", opened, appID, "Add admission", "Closes #67\n", false},
		{"text was never recorded", github.PR{Author: user(appID)}, appID, "", "", false},
		{"opened by the maintainer", github.PR{Author: user(maintainer), Title: "Add admission", Body: "Closes #67"}, appID, "Add admission", "Closes #67", false},
		{"author unknown", github.PR{Title: "Add admission", Body: "Closes #67"}, appID, "Add admission", "Closes #67", false},
		{"App account unknown", github.PR{Title: "Add admission"}, 0, "Add admission", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := prAdmitted(test.pr, test.app, test.title, test.body); got != test.want {
				t.Errorf("prAdmitted = %t, want %t", got, test.want)
			}
		})
	}
}

// An editor GitHub names without an account ID, and no edit time, is still an
// edit by someone unknown, never the author's original text.
func TestEditByAnUnknownAccountIsNotTheAuthors(t *testing.T) {
	unknownEdit := github.Attribution{Edited: true}
	if commentAdmitted(github.Comment{Author: user(maintainer), CreatedAt: base, Edit: unknownEdit}, trusts) {
		t.Error("comment edited by an account with no ID is admitted as the author's")
	}
	body := github.Issue{Author: user(maintainer), CreatedAt: base, BodyEdit: unknownEdit}
	if issueAdmitted(body, trusts, ready) {
		t.Error("issue body edited by an account with no ID is admitted as the author's")
	}
	body.Author, body.Labels = user(outsider), labelled(maintainer, time.Minute)
	if issueAdmitted(body, trusts, ready) {
		t.Error("a label vouched past an edit whose time is unknown")
	}
	title := github.Issue{Author: user(maintainer), CreatedAt: base, TitleEdit: unknownEdit}
	if issueAdmitted(title, trusts, ready) {
		t.Error("title edited by an account with no ID is admitted as the author's")
	}
}
