// Package facts owns which tracker and repository text may reach a model, and
// the sections that several roles put into their briefs: the issue and its
// comments, linked work, what a stop left, the other open issues, blocker
// chains, CI output and the merges since a plan. brief owns how they are laid
// out. What one role alone is asked belongs to that role's package.
//
// It imports no job, nothing of the loop and never control. Which logins are
// trusted and what the last poll found are the loop's, and are passed in.
package facts

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
)

// Briefs carry only text written by allowed authors: the issue, their comments
// and kindling's own findings. Shared instructions come from the role file, so
// the brief is the only part that differs between attempts of a role.

// Facts reads what a brief may say.
type Facts struct {
	Log        *slog.Logger
	GitHub     tracker
	Repo       func() string // the target repository, as owner/name
	Published  func(comment int64) bool
	Trusts     func(login string) bool
	DefaultRef func() string
	Git        repository
	Waits      func() *backlog.Graph // of the last complete poll, or nil
}

type tracker interface {
	Comments(ctx context.Context, n int) ([]github.Comment, error)
	OpenIssues(ctx context.Context, labels []string) ([]github.Issue, error)
	BlockedBy(ctx context.Context, n int) ([]github.Issue, error)
	Blocking(ctx context.Context, n int) ([]github.Issue, error)
	SubIssues(ctx context.Context, n int) ([]github.Issue, error)
	LinkedWork(ctx context.Context, n int, admittedBody func(string) bool, admittedComment func(github.Comment) bool) (github.WorkLinks, error)
	WorkIssue(ctx context.Context, ref github.WorkRef) (github.Issue, error)
	RepositoryOf(i github.Issue) string
	JobLog(ctx context.Context, id int64) (string, error)
	FailureAnnotations(ctx context.Context, id int64) ([]string, error)
}

type repository interface {
	LiteralMirrorGit(ctx context.Context) func(args ...string) ([]byte, error)
	IssueDir(n int) string
}

// IssueText returns what precedes a task: the issue, its admitted comments and
// what the ledger records of requirement decisions.
func (f *Facts) IssueText(ctx context.Context, o issue.Snapshot) (string, error) {
	comments, err := f.GitHub.Comments(ctx, o.Issue.Number)
	if err != nil {
		return "", err
	}
	b := brief.New("")
	f.WriteIssueText(b, o.Issue, comments)
	b.RequirementContext(o.Ledger)
	return b.Preamble(), nil
}

// WriteIssueText adds the issue and its admitted comments ahead of b's task.
func (f *Facts) WriteIssueText(b *brief.Brief, ghIssue github.Issue, comments []github.Comment) {
	b.Issue("# Issue #%d: %s\n\n%s", ghIssue.Number, ghIssue.Title, issue.StripMarkers(ghIssue.Body))
	f.WriteComments(b, "Comments", comments)
}

// WriteComments adds what admitted authors said, with the issue.
func (f *Facts) WriteComments(b *brief.Brief, title string, comments []github.Comment) {
	header := false
	for _, c := range comments {
		if !f.Admitted(c) {
			continue
		}
		if !header {
			b.Issue("## %s", title)
			header = true
		}
		b.Issue("**%s** wrote:\n\n%s", c.User.Login, strings.TrimSpace(c.Body))
	}
}

// Render is what a model may read of text by login: an admitted author's text
// without kindling's markers, which identify displays and mean nothing
// to a model. A marker is stripped only after admission, so an outsider cannot
// pass text off as kindling's.
func (f *Facts) Render(login, text string) (string, bool) {
	if !f.Trusts(login) {
		return "", false
	}
	return issue.StripMarkers(text), true
}

// Deliberate duplication: controlplane/admission commentAdmitted decides the
// same question for the control plane's briefs, by account ID and with the last
// writer. Join them when kindling's briefs move to the control plane's.
//
// Admitted reports whether a comment is text a person with a say wrote, not one
// of kindling's own.
func (f *Facts) Admitted(c github.Comment) bool {
	published := f.Published(c.ID)
	return !published && f.Trusts(c.User.Login) && !strings.Contains(c.Body, "<!-- kindling:")
}

// CIExcerpt returns the end of a failed Actions job's log.
func (f *Facts) CIExcerpt(ctx context.Context, id int64) string {
	log, err := f.GitHub.JobLog(ctx, id)
	if err != nil {
		f.Log.Warn("read job log", "job", id, "err", err)
		return "(the job's log could not be read)"
	}
	return "```\n" + proc.LastLines(log, 60) + "\n```"
}

// WriteInterruptedJobs lists the interrupted jobs and their annotations in at
// most limit bytes, keeping every job link.
func (f *Facts) WriteInterruptedJobs(ctx context.Context, b *strings.Builder, jobs []github.Job, limit int) {
	if len(jobs) == 0 {
		return
	}
	const (
		heading      = "\n### Interrupted jobs\n"
		unreadable   = "  Failure annotations could not be read.\n"
		openingFence = "\n  ```\n  "
		closingFence = "\n  ```\n"
	)
	// Keep every job link and share the remaining space across the annotations.
	links := make([]string, len(jobs))
	remaining := limit - len(heading)
	for i, job := range jobs {
		links[i] = fmt.Sprintf("\n- [%s](%s) (%s)\n", issue.Neutralise(job.Name), job.URL, job.Conclusion)
		remaining -= len(issue.Neutralise(links[i]))
	}
	share := remaining / len(jobs)

	b.WriteString(heading)
	for i, job := range jobs {
		b.WriteString(links[i])
		if share <= 0 {
			continue
		}
		messages, err := f.GitHub.FailureAnnotations(ctx, job.ID)
		switch {
		case err != nil:
			if len(unreadable) <= share {
				b.WriteString(unreadable)
			}
		case len(messages) > 0:
			message := issue.Neutralise(issue.LogTail(strings.Join(messages, "\n")))
			message = strings.ReplaceAll(message, "\n", "\n  ")
			available := share - len(openingFence+closingFence)
			if limit != math.MaxInt {
				// Filing neutralises the body again, which can expand references
				// that overlapped on the first pass.
				for {
					excess := len(issue.Neutralise(message)) - available
					if excess <= 0 {
						break
					}
					prefix := len(message) - excess - len("…")
					if prefix <= 0 {
						message = ""
						break
					}
					message = issue.TruncateBytes(message, prefix)
				}
				if message == "" {
					continue
				}
			}
			b.WriteString(openingFence)
			b.WriteString(message)
			b.WriteString(closingFence)
		}
	}
}

// WriteOpenIssues lists the other open issues of trusted authors.
func (f *Facts) WriteOpenIssues(ctx context.Context, b *brief.Brief, except int) error {
	open, err := f.GitHub.OpenIssues(ctx, nil)
	if err != nil {
		return err
	}
	b.Section("Other open issues")
	var others []string
	for _, i := range open {
		if i.Number != except && f.Trusts(i.User.Login) {
			others = append(others, fmt.Sprintf("#%d: %s", i.Number, i.Title))
		}
	}
	b.List(others)
	return nil
}

// WriteStop writes the need from the stop being triaged, looking past a trailing
// spent diagnosis and any triage decisions and refusals. It also writes handovers,
// the last check report and review, the plan, the history and the open pull request.
func (f *Facts) WriteStop(b *brief.Brief, o issue.Snapshot) {
	var need *ledger.Need
	if last := o.Ledger.WithoutSpentDiagnosis().BeforeTriage().Last(); last != nil && last.Outcome == ledger.OutcomeStopped && last.Need != nil {
		need = last.Need
	} else if last != nil && last.Requirement != nil {
		need = last.Need
		if stop := o.Ledger.RequirementAuthor(last.Requirement.Stop); stop != nil {
			b.RequirementNeed(*stop.Need)
		}
	} else if stop := o.ReleasedPrerequisite(); stop != nil && len(o.NamedOpen) > 0 {
		// The release starts the history below, so the need is shown here.
		need = stop.Need
		b.Text("The maintainer released the hold while %s, which the need below names, remained open.", issue.NumberList(o.NamedOpen))
	}
	if need != nil {
		b.Text("**Need.** %s\n\n%s\n\n%s", issue.Neutralise(need.Kind), issue.Neutralise(need.What), issue.Neutralise(need.Why))
		if need.Kind == ledger.NeedSplit {
			b.Text("**Remains.** %s", issue.Neutralise(need.State))
		}
	}
	f.WriteStopEvidence(b, o)
}

func (f *Facts) WriteStopEvidence(b *brief.Brief, o issue.Snapshot) {
	b.Handovers(o.Ledger, o.AuthorRole())
	if report := f.LastCheckReport(o); report != "" {
		b.Section("Last check report")
		b.Text("%s", issue.Neutralise(report))
	}
	if o.LatestReview != nil {
		b.Section("Latest review")
		b.Review(o.LatestReview)
	}
	if o.ReadablePlan() {
		b.Plan(o.Plan)
	}
	b.Section("History")
	var history []string
	for _, a := range o.Ledger.SinceRelease() {
		history = append(history, fmt.Sprintf("%s %s `%s` %s: %s", a.Started.UTC().Format("2006-01-02 15:04 UTC"),
			a.Role, a.Profile, a.Outcome, ledger.OneLine(issue.Neutralise(a.Detail), 160)))
	}
	b.List(history)
	if o.PR != nil && o.PR.State == "open" {
		b.Text("Open pull request #%d at %s.", o.PR.Number, o.PR.Head.SHA)
	} else {
		b.Text("There is no open pull request.")
	}
}

const lastCheckName = "last-check.md"

// WriteLastReport replaces the previous report so triage sees the latest
// check failure, if any.
func (f *Facts) WriteLastReport(n int, report string) {
	if err := os.WriteFile(filepath.Join(f.Git.IssueDir(n), lastCheckName), []byte(report), 0o644); err != nil {
		f.Log.Warn("write last check report", "issue", n, "err", err)
	}
}

// LastCheckReport returns what WriteLastReport kept, if the author's last
// attempt did not succeed.
func (f *Facts) LastCheckReport(o issue.Snapshot) string {
	if last := o.Ledger.LastAuthor(o.AuthorRole()); last == nil || last.Outcome == ledger.OutcomeDone {
		return ""
	}
	report, _ := os.ReadFile(filepath.Join(f.Git.IssueDir(o.Issue.Number), lastCheckName))
	return strings.TrimSpace(string(report))
}
