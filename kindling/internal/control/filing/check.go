package filing

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const maxKey = 64

var keyRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// OpenIssue returns issue n, or in problem why it is not an open issue
// of the repository. An error means that is unknown.
func (f *Filer) OpenIssue(ctx context.Context, n int) (i github.Issue, problem string, err error) {
	if i, err = f.gh.Issue(ctx, n); github.IsNotFound(err) {
		return i, fmt.Sprintf("#%d does not exist.", n), nil
	} else if err != nil {
		return i, "", err
	}
	if i.State != "open" || i.PullRequest != nil {
		problem = fmt.Sprintf("#%d is not an open issue.", n)
	}
	return i, problem, nil
}

func (f *Filer) CheckDraftCount(count int) error {
	if limit := f.config().Limits.FiledDrafts; count > limit {
		return Refusal(fmt.Sprintf("%d drafts; the limit is %d", count, limit))
	}
	return nil
}

// CheckDrafts refuses a batch that cannot be filed, before any write. It returns
// the external issues the drafts name, including completed prerequisites.
func (f *Filer) CheckDrafts(ctx context.Context, source int, drafts []issue.Draft) (map[int]github.Issue, error) {
	if err := f.CheckDraftCount(len(drafts)); err != nil {
		return nil, err
	}
	external := map[int]github.Issue{}
	read := func(what string, n int, epic, completedOK bool) error {
		i, ok := external[n]
		if !ok {
			var problem string
			var err error
			if i, problem, err = f.OpenIssue(ctx, n); err != nil {
				return err
			}
			if problem != "" {
				if !completedOK {
					return Refusal(what + ": " + problem)
				}
				if i.State != "closed" || i.StateReason != "completed" || i.PullRequest != nil {
					return Refusal(fmt.Sprintf("%s: #%d is not an open issue or one closed as completed", what, n))
				}
			}
			external[n] = i
		}
		// A completed prerequisite in the cache still needs to be open when
		// another reference uses it as a parent or dependant.
		if !completedOK && i.State != "open" {
			return Refusal(fmt.Sprintf("%s: #%d must be an open issue.", what, n))
		}
		if epic && !issue.IsEpic(i) {
			return Refusal(fmt.Sprintf("%s: #%d is not an epic.", what, n))
		}
		return nil
	}

	keys := map[string]bool{}
	for k, d := range drafts {
		what := func(field string) string { return fmt.Sprintf("draft %d (%q), %s", k+1, d.Key, field) }
		bad := func(field, format string, args ...any) error {
			return Refusal(what(field) + ": " + fmt.Sprintf(format, args...))
		}
		switch {
		case !keyRE.MatchString(d.Key) || len(d.Key) > maxKey:
			return nil, bad("key", "must be lower-case words joined by hyphens, at most %d characters", maxKey)
		case keys[d.Key]:
			return nil, bad("key", "is used by an earlier draft")
		case strings.TrimSpace(d.Title) == "" || strings.ContainsFunc(d.Title, unicode.IsControl):
			return nil, bad("title", "must be one line and not empty")
		case strings.TrimSpace(d.Body) == "":
			return nil, bad("body", "must not be empty")
		case !slices.Contains([]string{issue.DraftTask, issue.DraftDesign, issue.DraftSpike, issue.DraftEpic}, d.Kind):
			return nil, bad("kind", "%q is not task, design, spike or epic", d.Kind)
		case d.Parent != 0 && d.ParentDraft != 0:
			return nil, bad("parent", "names both an issue and a draft")
		case d.ParentDraft < 0 || d.ParentDraft > k:
			return nil, bad("parent_draft", "%d is not an earlier draft", d.ParentDraft)
		case d.ParentDraft != 0 && drafts[d.ParentDraft-1].Kind != issue.DraftEpic:
			return nil, bad("parent_draft", "draft %d is not an epic", d.ParentDraft)
		case d.Kind == issue.DraftEpic && !issue.HasDoneWhen(d.Body):
			return nil, bad("body", "an epic states a %s", issue.DoneWhenHeading)
		}
		keys[d.Key] = true
		for _, a := range d.Areas {
			name, ok := strings.CutPrefix(a, "area/")
			if !ok || name == "" || strings.Contains(a, ",") || strings.ContainsFunc(a, unicode.IsControl) {
				return nil, bad("areas", "%q is not an area/* label", a)
			}
		}
		for _, a := range d.After {
			if a < 1 || a > k {
				return nil, bad("after", "%d is not an earlier draft", a)
			}
		}
		if d.Parent != 0 {
			if err := read(what("parent"), d.Parent, true, false); err != nil {
				return nil, err
			}
		}
		for _, n := range d.BlockedBy {
			if err := read(what("blocked_by"), n, false, true); err != nil {
				return nil, err
			}
		}
		for _, n := range d.Blocks {
			if err := read(what("blocks"), n, false, false); err != nil {
				return nil, err
			}
		}
	}
	return external, nil
}

// CheckDraft returns why d can never be filed for the issue source, or "".
func (f *Filer) CheckDraft(ctx context.Context, source int, d issue.Draft) (string, error) {
	_, err := f.CheckDrafts(ctx, source, []issue.Draft{d})
	var r Refusal
	if errors.As(err, &r) {
		return r.Error(), nil
	}
	return "", err
}

// BodySetter rewrites an issue's body if it still reads as expected.
type BodySetter interface {
	SetIssueBody(ctx context.Context, n int, body, expected string) error
}

// ReplaceBody rewrites the body of i as read, refusing one edited since.
func ReplaceBody(ctx context.Context, gh BodySetter, i github.Issue, body string) error {
	err := gh.SetIssueBody(ctx, i.Number, body, i.Body)
	if errors.Is(err, github.ErrIssueBodyChanged) {
		return Refusal(fmt.Sprintf("Issue #%d changed before Kindling could rewrite its body.", i.Number))
	}
	return err
}
