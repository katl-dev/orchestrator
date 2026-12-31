// Package admission owns the rule of docs/design/delivery.md#what-a-model-may-read:
// only text a trusted account wrote or vouched for reaches a model. A brief or
// context builder takes the Text and Material this package returns, and Text
// has no constructor outside it, so unadmitted text cannot be passed on.
//
// Material reads use fresh data and keep no decision, so an outsider's edit,
// a label applied again or a change to the maintainer list takes effect at
// the next read. Whatever cannot be established, such as an author, an editor
// or a time, means the text is not admitted.
package admission

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
)

// Text is admitted text. Only this package makes one.
type Text struct{ s string }

func (t Text) String() string { return t.s }

// Comment is an admitted comment, review body or review comment.
type Comment struct {
	ID          int64
	Kind, State string
	AuthorID    int64
	Body        Text
	CreatedAt   time.Time
}

// Material is what a brief may hold of one issue or pull request. When
// Admitted is false the title and body are absent. A pull request can
// still have admitted comments. Withheld counts unadmitted texts for the
// event log. AppTexts counts non-empty App comments and reviews left out.
type Material struct {
	Admitted    bool
	Title, Body Text
	// Issue field revisions come from the same read as the admitted text.
	TitleWrittenAt, BodyWrittenAt time.Time
	RewriteRevision               string
	Comments                      []Comment
	Withheld                      int
	AppTexts                      int
}

// Admitter applies the admission rule to what GitHub holds.
type Admitter struct {
	cache       *github.Cache
	client      *github.Client
	heads       *heads.Attributor
	maintainers []int64
}

// New returns an Admitter for the deployment's list of maintainer account IDs.
func New(cache *github.Cache, client *github.Client, attributor *heads.Attributor, maintainers []int64) *Admitter {
	return &Admitter{cache: cache, client: client, heads: attributor, maintainers: slices.Clone(maintainers)}
}

// trust is the deployment's list with the App's own account.
type trust struct {
	app         int64
	maintainers []int64
}

// account reports whether text by this account is trusted. An unknown account
// has ID 0, which nothing trusts.
func (t trust) account(id int64) bool {
	return id > 0 && (id == t.app || slices.Contains(t.maintainers, id))
}

// maintainer reports whether this account may vouch with a label. The App never
// does, even when the list names it.
func (t trust) maintainer(id int64) bool {
	return id > 0 && id != t.app && slices.Contains(t.maintainers, id)
}

func (a *Admitter) trust(ctx context.Context) (trust, error) {
	app, err := a.client.AppAccountID(ctx)
	if err != nil {
		return trust{}, fmt.Errorf("establish the App's account: %w", err)
	}
	if app <= 0 {
		return trust{}, errors.New("the App's account ID is unknown")
	}
	return trust{app: app, maintainers: a.maintainers}, nil
}

// TrustedAccount reports whether id belongs to the App or a configured maintainer.
func (a *Admitter) TrustedAccount(ctx context.Context, id int64) (bool, error) {
	if id <= 0 {
		return false, nil
	}
	t, err := a.trust(ctx)
	return t.account(id), err
}

// lastWriter is who wrote a field last and when. A field with no sign of an
// edit was written by its author when it was created. Any sign of one, an
// editor GitHub names or an edit time, makes the edit the last write: the
// editor stands even when its time is unknown, and an editor whose account ID
// is unknown stays unknown rather than falling back to the author. A time GitHub did not give is left zero for the
// caller to refuse, never filled in from the creation time.
func lastWriter(author github.Actor, created time.Time, edit github.Attribution) (github.Actor, time.Time) {
	if hasEdit(edit) {
		return edit.Actor, edit.At
	}
	return author, created
}

func hasEdit(edit github.Attribution) bool {
	return edit.Edited || edit.ID != "" || edit.Actor.ID != 0 || !edit.At.IsZero()
}

// ordinaryIssueAdmission applies the independent author and readiness routes.
// The title's last writer is
// the latest rename event and the body's is the body editor, which GitHub
// records independently, so neither stands in for the other.
func ordinaryIssueAdmission(issue github.Issue, t trust, readyLabel string) (bool, ReadinessApplication) {
	titleWriter, titleAt := lastWriter(issue.Author, issue.CreatedAt, issue.TitleEdit)
	bodyWriter, bodyAt := lastWriter(issue.Author, issue.CreatedAt, issue.BodyEdit)
	if t.account(issue.Author.ID) && t.account(titleWriter.ID) && t.account(bodyWriter.ID) {
		return true, ReadinessApplication{}
	}
	// A label vouches only for text written before it, and only as a person's
	// act: both field times and the label's must be known.
	event := issue.Labels[readyLabel]
	if readyLabel != "" && qualifies(event, t, titleAt, bodyAt) {
		return true, readinessApplication(readyLabel, event)
	}
	return false, ReadinessApplication{}
}

func qualifies(label github.Attribution, t trust, titleAt, bodyAt time.Time) bool {
	return t.maintainer(label.Actor.ID) && !label.At.IsZero() && !titleAt.IsZero() && !bodyAt.IsZero() &&
		label.At.After(titleAt) && label.At.After(bodyAt)
}

// Deliberate duplication: kindling/internal/control/brief.go admitted decides
// the same question for kindling's own briefs, by login and without the last
// writer. Join them when kindling's briefs move to the control plane's.
//
// commentAdmitted applies the comment row: a trusted account authored the text
// and last wrote it.
func commentAdmitted(c github.Comment, t trust) bool {
	writer, _ := lastWriter(c.Author, c.CreatedAt, c.Edit)
	return t.account(c.Author.ID) && t.account(writer.ID)
}

// prAdmitted applies the pull request row: the App opened it and its text is
// the text the control plane recorded. Text not yet recorded matches nothing.
func prAdmitted(pr github.PR, appID int64, recordedTitle, recordedBody string) bool {
	return appID > 0 && recordedTitle != "" && pr.Author.ID == appID &&
		pr.Title == recordedTitle && pr.Body == recordedBody
}

// admitComments keeps admitted comments and counts two kinds of omissions.
// The App's text reaches a model from the store's records.
func admitComments(m *Material, comments []github.Comment, t trust) {
	for _, c := range comments {
		switch {
		case c.Body == "":
		case c.Author.ID == t.app:
			m.AppTexts++
		case commentAdmitted(c, t):
			m.Comments = append(m.Comments, Comment{
				ID:        c.ID,
				Kind:      c.Kind,
				State:     c.State,
				AuthorID:  c.Author.ID,
				Body:      Text{c.Body},
				CreatedAt: c.CreatedAt,
			})
		default:
			m.Withheld++
		}
	}
}

// ListedPR pairs a snapshot with the matching text recorded for its WorkItem.
type ListedPR struct {
	PR          github.PR
	Title, Body string
}

// ListedMaterial recomputes admission for a collection with one trust read.
// Its result only contains the admitted titles and bodies.
func (a *Admitter) ListedMaterial(ctx context.Context, issues map[int]github.Issue, readyLabel string, prs []ListedPR) (map[int]Material, error) {
	t, err := a.trust(ctx)
	if err != nil {
		return nil, err
	}
	result := make(map[int]Material, len(issues)+len(prs))
	for _, issue := range issues {
		admitted, _, err := a.evaluateIssue(ctx, issue, readyLabel, t)
		if err != nil {
			return nil, err
		}
		if admitted {
			result[issue.Number] = Material{Admitted: true, Title: Text{issue.Title}, Body: Text{issue.Body}}
		}
	}
	for _, pair := range prs {
		if prAdmitted(pair.PR, t.app, pair.Title, pair.Body) {
			result[pair.PR.Number] = Material{Admitted: true, Title: Text{pair.PR.Title}, Body: Text{pair.PR.Body}}
		}
	}
	return result, nil
}

// IssueAdmitted checks a supplied issue snapshot without refreshing it.
// Use IssueMaterial for a fresh decision before admitting a WorkItem.
func (a *Admitter) IssueAdmitted(ctx context.Context, issue github.Issue, readyLabel string) (bool, error) {
	admitted, _, err := a.EvaluateIssue(ctx, issue, readyLabel)
	return admitted, err
}

// IssueMaterial returns what a brief may hold of issue n. readyLabel is the
// target's readiness label, work.ready_label. An issue whose title and body are
// not admitted yields Admitted false and nothing else, so its WorkItem starts
// no attempt from that read. A failed read is an error and never a partial
// Material.
func (a *Admitter) IssueMaterial(ctx context.Context, n int, readyLabel string) (Material, error) {
	t, err := a.trust(ctx)
	if err != nil {
		return Material{}, err
	}
	// A webhook for an outsider's edit can arrive after this call, so the
	// decision is made from a read made now and never from the cache.
	issue, err := a.cache.RefreshIssue(ctx, n)
	if err != nil {
		return Material{}, err
	}
	return a.issueMaterial(ctx, issue, readyLabel, t)
}

// IssueMaterialFromSnapshot applies admission to the caller's live issue read
// so its routing decision and brief refer to the same revision.
func (a *Admitter) IssueMaterialFromSnapshot(ctx context.Context, issue github.Issue, readyLabel string) (Material, error) {
	t, err := a.trust(ctx)
	if err != nil {
		return Material{}, err
	}
	return a.issueMaterial(ctx, issue, readyLabel, t)
}

func (a *Admitter) issueMaterial(ctx context.Context, issue github.Issue, readyLabel string, t trust) (Material, error) {
	admitted, _, err := a.evaluateIssue(ctx, issue, readyLabel, t)
	if err != nil || !admitted {
		return Material{}, err
	}
	comments, err := a.client.IssueComments(ctx, issue.Number)
	if err != nil {
		return Material{}, err
	}
	_, titleAt := lastWriter(issue.Author, issue.CreatedAt, issue.TitleEdit)
	_, bodyAt := lastWriter(issue.Author, issue.CreatedAt, issue.BodyEdit)
	m := Material{Admitted: true, Title: Text{issue.Title}, Body: Text{issue.Body}, TitleWrittenAt: titleAt, BodyWrittenAt: bodyAt}
	if revision, ok := RewriteRevision(issue); ok {
		m.RewriteRevision = revision.Key()
	}
	admitComments(&m, comments, t)
	return m, nil
}

// PRMaterial returns what a brief may hold of pull request n: its text when it
// is the text the control plane recorded for a pull request the App opened,
// and its conversation, reviews and review comments that are admitted. A
// review comment that did not fit the page read counts as withheld.
func (a *Admitter) PRMaterial(ctx context.Context, n int, recordedTitle, recordedBody string) (Material, error) {
	t, err := a.trust(ctx)
	if err != nil {
		return Material{}, err
	}
	pr, err := a.cache.RefreshPR(ctx, n)
	if err != nil {
		return Material{}, err
	}
	conversation, err := a.client.PRComments(ctx, n)
	if err != nil {
		return Material{}, err
	}
	reviews, err := a.client.PRReviews(ctx, n)
	if err != nil {
		return Material{}, err
	}
	m := Material{Admitted: prAdmitted(pr, t.app, recordedTitle, recordedBody), Withheld: reviews.Unread}
	admitComments(&m, conversation, t)
	admitComments(&m, reviews.Comments, t)
	if m.Admitted {
		m.Title, m.Body = Text{pr.Title}, Text{pr.Body}
	} else {
		// The pull request's title and body are one text the brief goes without.
		m.Withheld++
	}
	return m, nil
}

// HeadAdmitted reports whether the head commit of the WorkItem's branch may
// reach a model, by the head-attribution case of the rule. The attributor owns
// the record of pushes and branch moves.
//
// A commit the store records a runner's push of is admitted without the App's
// account, so an unavailable lookup does not reject it. The account is looked
// up only when the attributor asks whether an activity entry's actor is
// trusted. Until it is known the App's entries are not trusted, and a head not
// admitted for that reason returns the lookup's error, so the caller tries
// again and the item is not shown as waiting on attribution.
func (a *Admitter) HeadAdmitted(ctx context.Context, workItem controlplane.Key, branch, head string) (bool, error) {
	return a.withHeadTrust(ctx, func(trusted func(int64) bool) (bool, error) {
		return a.heads.Admit(ctx, workItem, branch, head, trusted)
	})
}

// HeadReadable applies the same head attribution to tracker reads without a WorkItem wait.
func (a *Admitter) HeadReadable(ctx context.Context, branch, head string) (bool, error) {
	return a.withHeadTrust(ctx, func(trusted func(int64) bool) (bool, error) {
		return a.heads.Readable(ctx, branch, head, trusted)
	})
}

func (a *Admitter) withHeadTrust(ctx context.Context, decide func(func(int64) bool) (bool, error)) (bool, error) {
	var app int64
	var lookupErr error
	trusted := func(id int64) bool {
		if app == 0 && lookupErr == nil {
			app, lookupErr = a.client.AppAccountID(ctx)
		}
		return trust{app: app, maintainers: a.maintainers}.account(id)
	}
	admitted, err := decide(trusted)
	if err == nil && !admitted && lookupErr != nil {
		return false, fmt.Errorf("establish the App's account: %w", lookupErr)
	}
	return admitted, err
}

// RecordWithheld records on key that the brief named brief left texts out, so
// the maintainer can see that an agent did not read them. A brief with none
// records nothing. brief identifies the brief being built, such as the attempt
// it is for, and is the repeat detection: recording again for the same brief,
// after a restart or a repeated reconcile, is a no-op, while a later brief
// records its own count even when it equals this one.
func RecordWithheld(ctx context.Context, store *controlplane.Store, key controlplane.Key, brief string, m Material) error {
	if m.Withheld == 0 {
		return nil
	}
	if brief == "" {
		return errors.New("a withheld count needs the brief it belongs to")
	}
	_, err := store.RecordEventOnce(ctx, key, "withheld:"+brief, fmt.Sprintf("withheld %d texts from the brief", m.Withheld))
	return err
}
