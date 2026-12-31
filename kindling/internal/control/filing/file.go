package filing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Standing is the issue that stands for a draft.
type Standing struct {
	Issue   github.Issue
	Matched bool // an existing issue stands for the draft; nothing was filed
}

// Refusal is a step of filing that no retry can carry out. Its caller makes the
// source issue Action needed with it.
type Refusal string

func (r Refusal) Error() string { return string(r) }

// Hooks places source-specific transfers inside the same registration
// as the batch. The closing write itself remains with the caller.
type Hooks struct {
	Before       func() error
	Verify       func([]Standing) error
	Destinations []github.Issue
	replacement  *issue.ReplacementBatch
}

// File files the drafts of source, and returns in draft order the issue
// that stands for each. A draft whose key is already on an issue kindling
// opened files nothing, and neither does one that repeats an issue: the issue it
// repeats stands for it and gets the draft's links and its Done-when in a
// comment. Drafts are filed in order, put under their parents and then linked,
// and every parent and link is read back before the call returns without error.
// A draft without a parent goes under the parent of home, the issue being
// closed, which source may not be: a pull request has none. No link is removed.
//
// A refusal means no retry can carry the batch out. A pending epic split
// pauses filing until the home is requeued. Repeating the call is safe: each
// step looks for its own earlier effect first, and the corpus each draft is
// compared with does not depend on what an earlier pass filed.
func (f *Filer) File(ctx context.Context, source, home int, note string, drafts []issue.Draft, hooks ...Hooks) (_ []Standing, resultErr error) {
	var hook Hooks
	if len(hooks) > 0 {
		hook = hooks[0]
	}
	registration := store.Batch{Source: source, Home: home, Key: batchKey(drafts)}
	defer func() {
		var rejected Refusal
		if hook.replacement == nil && errors.As(resultErr, &rejected) {
			if home > 0 {
				var epic int
				f.placementMu.Lock()
				changed, err := f.store.Update(home, func(d *issue.Document) bool {
					if p := d.EpicSplit; p.BelongsTo(registration.Source, registration.Key) {
						epic = p.Epic
						p.Refused = true
						p.Refusals++
						p.LastRefusal = rejected.Error()
						return true
					}
					return false
				})
				if err == nil && changed {
					f.wakeSplitWaiters(epic)
				}
				f.placementMu.Unlock()
				if err != nil {
					resultErr = err
					return
				}
			}
			if err := f.store.RefuseFiling(registration); err != nil {
				resultErr = err
			}
		}
	}()
	if len(drafts) == 0 && len(hooks) == 0 {
		return nil, nil
	}
	var saved *issue.EpicSplit
	var previous *issue.EpicSplit
	var reviewFilings map[string]issue.ReviewFiling
	var savedStanding map[string]int
	if home > 0 {
		doc, err := f.store.Load(home)
		if err != nil {
			return nil, err
		}
		reviewFilings = doc.ReviewFilings[source]
		savedStanding = doc.Filed[source]
		if doc.EpicSplit.BelongsTo(registration.Source, registration.Key) {
			saved = doc.EpicSplit
		} else {
			previous = doc.EpicSplit
			for i := len(doc.CompletedEpicSplits) - 1; i >= 0; i-- {
				p := &doc.CompletedEpicSplits[i]
				if p.Source == source && p.Batch == registration.Key && !p.Refused {
					saved = p
					break
				}
			}
		}
	}
	external, err := f.CheckDrafts(ctx, source, drafts)
	if err != nil {
		return nil, err
	}
	all, err := f.gh.Items(ctx, time.Time{})
	if err != nil {
		return nil, err
	}
	known := map[int]github.Issue{}
	for _, i := range all {
		if i.PullRequest == nil {
			known[i.Number] = i
		}
	}
	filedFor := f.FiledFor(source, known)
	bindings, err := f.store.FilingBindings(registration)
	if err != nil {
		return nil, err
	}
	if hook.replacement != nil {
		for _, d := range drafts {
			key := d.FilingKey()
			if n := savedStanding[key]; n > 0 && bindings[key] == 0 {
				bindings[key] = n
			}
		}
	}
	for key, n := range bindings {
		// The registration can know a creation whose list representation is
		// still missing. Read that issue directly before considering a create.
		i, err := f.gh.Issue(ctx, n)
		if hook.replacement != nil && github.IsNotFound(err) {
			return nil, Refusal(fmt.Sprintf("Replacement filing issue #%d no longer exists.", n))
		}
		if err != nil {
			return nil, err
		}
		if found := filedFor[key]; hook.replacement != nil && found.Number != 0 && found.Number != n {
			return nil, Refusal(fmt.Sprintf("Draft %q has conflicting issues #%d and #%d.", key, n, found.Number))
		}
		known[n], filedFor[key] = i, i
	}

	if home == 0 {
		filed, err := f.review.Filed()
		if err != nil {
			return nil, err
		}
		for key, number := range filed {
			if i, ok := known[number]; ok {
				filedFor[key] = i
			}
		}
	}
	for _, d := range drafts {
		if i, ok := filedFor[d.FilingKey()]; ok && d.OriginKey != "" && i.State != "open" {
			return nil, Refusal(fmt.Sprintf("Draft %q was filed as #%d, which has since closed.", d.Key, i.Number))
		}
	}
	batch := map[string]bool{}
	for _, d := range drafts {
		batch[d.FilingKey()] = true
	}
	// parents holds each issue's parent as the corpus groups by it. An issue
	// filed for a draft here has the parent the draft resolved to, whether or not
	// it has been put there yet.
	parents := map[int]int{}
	for n, i := range known {
		parents[n] = f.gh.ParentOf(i)
	}
	homeParent := parents[home]
	var defaultParent *github.Issue
	if hook.replacement == nil && homeParent != 0 && slices.ContainsFunc(drafts, func(d issue.Draft) bool { return d.Parent == 0 && d.ParentDraft == 0 }) {
		p, ok := known[homeParent]
		if !ok || issue.IsEpic(p) {
			// A previous close can already be visible on the issue while
			// the corpus still lists it as open.
			if p, _, err = f.OpenIssue(ctx, homeParent); err != nil {
				return nil, err
			}
		}
		if p.Number != 0 && (!issue.IsEpic(p) || p.State == "open") {
			defaultParent = &p
		}
	}

	stood := make([]Standing, len(drafts))
	resolved := make([]*github.Issue, len(drafts))
	now := time.Now()
	notes := make([]string, len(drafts))
	var endpoints []store.Endpoint
	destinations := map[int]bool{} // true for required destinations, false for a default parent
	for _, i := range hook.Destinations {
		if issue.IsEpic(i) {
			destinations[i.Number] = true
			endpoints = append(endpoints, store.Endpoint{Number: i.Number, Epic: true})
		}
	}
	// Resolve matches before writing anything. A new parent's temporary
	// negative number cannot match any existing issue or its parent.
	savedPlacements := map[string]issue.EpicPlacement{}
	if saved != nil {
		for _, p := range saved.Placements {
			savedPlacements[p.Key] = p
		}
	}
	for k, d := range drafts {
		switch {
		case d.Parent != 0:
			p := external[d.Parent]
			resolved[k] = &p
		case d.ParentDraft != 0:
			p := stood[d.ParentDraft-1].Issue
			resolved[k] = &p
		default:
			resolved[k] = defaultParent
		}
		if saved != nil {
			placement, ok := savedPlacements[d.FilingKey()]
			if !ok || len(savedPlacements) != len(drafts) {
				return nil, Refusal("The pending epic split's batch changed.")
			}
			resolved[k] = nil
			if placement.Parent != 0 {
				p, err := f.gh.Issue(ctx, placement.Parent)
				if err != nil {
					return nil, err
				}
				resolved[k] = &p
			}
			var i github.Issue
			if placement.Matched {
				var problem string
				i, problem, err = f.OpenIssue(ctx, placement.Child)
				if problem != "" {
					return nil, Refusal(fmt.Sprintf("The pending epic split's draft %q lost its match. %s", d.Key, problem))
				}
			} else {
				i, err = f.gh.Issue(ctx, placement.Child)
			}
			if err != nil {
				return nil, err
			}
			stood[k] = Standing{Issue: i, Matched: placement.Matched}
			if !placement.Matched {
				endpoints = append(endpoints, store.Endpoint{Key: d.FilingKey(), Number: i.Number, Epic: d.Kind == issue.DraftEpic})
			}
			if resolved[k] != nil {
				endpoints = append(endpoints, store.Endpoint{Number: placement.Parent, Epic: issue.IsEpic(*resolved[k])})
				destinations[placement.Parent] = true
			}
			continue
		}
		parent := 0
		if resolved[k] != nil {
			parent = resolved[k].Number
		}

		if parent > 0 {
			if issue.IsEpic(*resolved[k]) {
				destinations[parent] = destinations[parent] || d.Parent != 0 || d.ParentDraft != 0
				endpoints = append(endpoints, store.Endpoint{Number: parent, Epic: true})
			}
		}
		key := d.FilingKey()
		i, filed := filedFor[key]
		filing := reviewFilings[key]
		var matchedNumber int
		if d.ReviewOrigin != nil {
			if filing.Origin.Equal(*d.ReviewOrigin) {
				matchedNumber = filing.Matched
			}
			if matchedNumber == 0 && !filed {
				// An older filing can already have bound a standing issue
				// without recording how intake found it.
				matchedNumber = savedStanding[key]
			}
		}
		var matched github.Issue
		if matchedNumber != 0 {
			// The pin survives edits, but only while the issue is open.
			current, problem, err := f.OpenIssue(ctx, matchedNumber)
			if err != nil {
				return nil, err
			}
			if problem == "" {
				matched = current
			} else {
				// The list can lag the direct read. Keep a recently closed
				// issue available for the resemblance note on a new issue.
				all = slices.DeleteFunc(all, func(i github.Issue) bool { return i.Number == matchedNumber })
				if current.Number != 0 && current.PullRequest == nil {
					all = append(all, current)
					parents[matchedNumber] = f.gh.ParentOf(current)
				}
				matchedNumber = 0
			}
		}
		if filed && matchedNumber == 0 {
			stood[k] = Standing{Issue: i, Matched: home == 0 && !f.ownedByBatch(i, source, batch)}
			if !stood[k].Matched {
				endpoints = append(endpoints, store.Endpoint{Key: d.FilingKey(), Number: i.Number, Epic: d.Kind == issue.DraftEpic})
			} else if issue.IsEpic(i) && i.State == "open" {
				destinations[i.Number] = true
				endpoints = append(endpoints, store.Endpoint{Number: i.Number, Epic: true})
			}
			parents[i.Number] = parent
			continue
		}

		draftNote := note
		if matchedNumber == 0 && !d.Distinct {
			corpus := map[int]github.Issue{}
			for _, i := range all {
				if f.Comparable(i, d, source, home, parent, now) && !f.ownedByBatch(i, source, batch) {
					corpus[i.Number] = i
				}
			}
			near := func(n int) bool { return parent != 0 && parents[n] == parent }
			// A repeat within the batch is caught by the draft's key, and the
			// drafts of a batch are distinct work, so none is compared with another.
			var ok bool
			matched, ok = Duplicate(issues.Text{Title: d.Title, Body: d.Body}, corpus, near)
			if ok && matched.State != "open" {
				draftNote = fmt.Sprintf("%s\n\nThis resembles #%d, closed within the last 30 days, which no longer stands for it.", note, matched.Number)
				matched = github.Issue{} // Only open matches stand.
			}
		}
		if matched.Number != 0 {
			if issue.IsEpic(matched) && matched.State == "open" {
				destinations[matched.Number] = true
				endpoints = append(endpoints, store.Endpoint{Number: matched.Number, Epic: true})
			}
			stood[k] = Standing{Issue: matched, Matched: true}
			continue
		}

		notes[k] = draftNote
		stood[k].Issue.Number = -k - 1
		endpoints = append(endpoints, store.Endpoint{Key: d.FilingKey(), Epic: d.Kind == issue.DraftEpic})
	}

	if hook.replacement != nil {
		for k, result := range stood {
			if result.Issue.Number <= 0 {
				continue
			}
			if f.replacementHeld(result.Issue, nil) {
				return nil, ErrReplacementHeld
			}
			if err := f.checkReplacementBody(source, note, drafts[k], result.Issue); err != nil {
				return nil, err
			}
		}
	}

	if saved != nil {
		// Restore closure registrations even if a hold released the original
		// batch's endpoints. Completed groups are recovered by their bindings.
		doc, err := f.store.Load(home)
		if err != nil {
			return nil, err
		}
		for _, p := range doc.CompletedEpicSplits {
			if p.Source != source || p.Batch != registration.Key || p.Refused {
				continue
			}
			for key, n := range p.Numbers {
				endpoints = append(endpoints, store.Endpoint{Key: p.GroupKey(key), Number: n, Epic: true})
			}
		}
	}
	// Finish the previous split before registering its replacement. Applying
	// the split registers its groups under the old batch and can supersede a
	// registration from the same source.
	if previous != nil {
		if err := f.settlePreviousEpicSplit(ctx, registration); err != nil {
			return nil, err
		}
	}
	if err := f.store.RegisterFiling(registration, endpoints); err != nil {
		return nil, err
	}

	// A close could have won between the initial read and registration.
	// A claimed close excludes us, and a confirmed close is visible here.
	for n, required := range destinations {
		if _, problem, err := f.OpenIssue(ctx, n); err != nil {
			return nil, err
		} else if problem != "" {
			// No writes from this pass have taken place.
			if !required {
				// A default parent may have closed before registration. Resolve
				// placement again against the current parent on the next pass.
				return nil, fmt.Errorf("default parent changed: %s", problem)
			}
			return nil, Refusal(problem)
		}
	}
	if hook.Before != nil {
		if err := hook.Before(); err != nil {
			return nil, err
		}
	}
	for k, d := range drafts {
		if saved == nil && d.ParentDraft != 0 {
			p := stood[d.ParentDraft-1].Issue
			resolved[k] = &p
		}
		if stood[k].Matched {
			matched := stood[k].Issue
			if d.ReviewOrigin != nil {
				if err := f.rememberReviewFiling(home, source, d.FilingKey(), issue.ReviewFiling{
					Origin:   *d.ReviewOrigin,
					Matched:  matched.Number,
					Revision: Revision(matched.Title, matched.Body),
				}); err != nil {
					return nil, err
				}
			}
			if home == 0 {
				// Persist the match before publishing its display.
				if err := f.review.Bind(map[string]int{d.FilingKey(): matched.Number}); err != nil {
					return nil, err
				}
			}
			if err := f.commentDraft(ctx, home, source, d, matched); err != nil {
				return nil, err
			}
			continue
		}
		if stood[k].Issue.Number > 0 {
			continue
		}
		title, body, err := DraftText(source, notes[k], d)
		if err != nil {
			return nil, err
		}
		if d.ReviewOrigin != nil {
			if err := f.rememberReviewFiling(home, source, d.FilingKey(), issue.ReviewFiling{
				Origin:   *d.ReviewOrigin,
				Revision: Revision(title, body),
			}); err != nil {
				return nil, err
			}
		}
		var i github.Issue
		if hook.replacement != nil {
			part := hook.replacement.Parts[k]
			i, err = f.createReplacementIssue(ctx, registration, d.FilingKey(), title, func(ctx context.Context) (github.Issue, error) {
				return f.submitIssue(ctx, title, body, part.Labels, "", part.Priority, hook.replacement.Milestone)
			})
		} else {
			i, err = f.submitDraft(ctx, d, title, body)
		}
		if err != nil {
			return nil, err
		}
		if err := f.store.RegisterFiling(registration, []store.Endpoint{{Key: d.FilingKey(), Number: i.Number, Epic: d.Kind == issue.DraftEpic}}); err != nil {
			return nil, err
		}
		stood[k] = Standing{Issue: i}
	}

	if len(stood) == 0 {
		// A transfer-only closure has no standing issues to bind.
	} else if home == 0 {
		filed := map[string]int{}
		for i, result := range stood {
			filed[drafts[i].FilingKey()] = result.Issue.Number
		}
		if err := f.review.Bind(filed); err != nil {
			return nil, err
		}
	} else if err := f.store.Edit(home, func(d *issue.Document) {
		if d.Filed == nil {
			d.Filed = make(map[int]map[string]int)
		}
		if d.Filed[source] == nil {
			d.Filed[source] = make(map[string]int)
		}
		for i, result := range stood {
			d.Filed[source][drafts[i].FilingKey()] = result.Issue.Number
		}
	}); err != nil {
		return nil, err
	}

	if err := f.putUnderParents(ctx, registration, drafts, stood, resolved, hook.replacement != nil); err != nil {
		return nil, err
	}
	if hook.replacement != nil {
		if err := f.verifyReplacementParts(ctx, source, hook.replacement, stood, true); err != nil {
			return nil, err
		}
		if err := f.preflightReplacementChain(ctx, stood); err != nil {
			return nil, err
		}
	}
	if err := f.linkDrafts(ctx, drafts, stood, external); err != nil {
		return nil, err
	}
	if hook.Verify != nil {
		if err := hook.Verify(stood); err != nil {
			return nil, err
		}
	}
	verified := make([]int, len(stood))
	for k, st := range stood {
		verified[k] = st.Issue.Number
	}
	if hook.replacement != nil {
		if err := f.verifyReplacementChain(ctx, stood); err != nil {
			return nil, err
		}
		return stood, f.store.Edit(home, func(d *issue.Document) { d.ReplacementBatch.Verified = verified })
	}
	epics, err := f.store.FinishFiling(registration, verified...)
	if err != nil {
		return nil, err
	}
	for _, n := range epics {
		f.wake(n)
	}
	return stood, nil
}

func batchKey(drafts []issue.Draft) string {
	keys := make([]string, len(drafts))
	for k, d := range drafts {
		keys[k] = d.FilingKey()
	}
	slices.Sort(keys)
	return strings.Join(keys, ",")
}

// FiledFor returns the issue kindling opened for each draft key of source, open
// or closed. When a race left two, the earlier one stands.
func (f *Filer) FiledFor(source int, known map[int]github.Issue) map[string]github.Issue {
	found := map[string]github.Issue{}
	for _, i := range known {
		// An unreadable marker cannot be one kindling wrote, and must not stop
		// every other filing.
		o, err := issue.OriginOf(i, f.trusts)
		if err != nil || o == nil || o.For != source {
			continue
		}
		if have, ok := found[o.DraftKey()]; !ok || i.Number < have.Number {
			found[o.DraftKey()] = i
		}
	}
	return found
}

// RepositoryDrafts returns the issue standing for each draft key filed for the
// repository as a whole, open or closed.
func (f *Filer) RepositoryDrafts(ctx context.Context) (map[string]github.Issue, error) {
	all, err := f.gh.Items(ctx, time.Time{})
	if err != nil {
		return nil, err
	}
	known := map[int]github.Issue{}
	for _, i := range all {
		if i.PullRequest == nil {
			known[i.Number] = i
		}
	}
	return f.FiledFor(0, known), nil
}

// Create opens the issue for d. A repeat is detected by the next pass,
// which finds the origin marker in the issue kindling authored.
func (f *Filer) Create(ctx context.Context, source int, note string, d issue.Draft) (github.Issue, error) {
	title, text, err := DraftText(source, note, d)
	if err != nil {
		return github.Issue{}, err
	}
	return f.submitDraft(ctx, d, title, text)
}

func (f *Filer) submitDraft(ctx context.Context, d issue.Draft, title, text string) (github.Issue, error) {
	labels, typ := f.draftLabels(d)
	return f.submitIssue(ctx, title, text, labels, typ, draftPriority(d), 0)
}

func (f *Filer) draftLabels(d issue.Draft) ([]string, string) {
	var labels []string
	typ := ""
	switch d.Kind {
	case issue.DraftTask:
		labels = append([]string{issue.LabelTask}, f.config().Issues.Labels...)
		if d.NoPlan {
			labels = append(labels, issue.LabelNoPlan)
		}
	case issue.DraftDesign:
		labels = []string{f.config().Issues.DesignLabel}
	case issue.DraftSpike:
		labels = []string{f.config().Issues.SpikeLabel}
	case issue.DraftEpic:
		labels, typ = []string{issue.LabelEpic}, issue.TypeEpic
	}
	// Labels and priority ride on the create, whose repeat the origin marker
	// detects. An issue that already stands for the draft keeps both.
	if d.Defect == issue.DefectMerged || d.Defect == issue.DefectFailsCheck {
		labels = append(labels, issue.LabelBug)
	}
	labels = slices.DeleteFunc(slices.Concat(labels, d.Areas), func(l string) bool {
		return l == issue.LabelActionNeeded || l == issue.LabelDuplicate || strings.HasPrefix(l, issue.LabelPriorityPrefix)
	})
	slices.Sort(labels)
	labels = slices.Compact(labels)
	return labels, typ
}

func (f *Filer) submitIssue(ctx context.Context, title, text string, labels []string, typ, option string, milestone int) (github.Issue, error) {
	var fields map[int64]string
	var fieldID int64
	var fieldErr error
	if option != "" {
		fieldID, fieldErr = f.gh.SingleSelectFieldID(ctx, issue.PriorityField, option)
		if fieldErr == nil {
			fields = map[int64]string{fieldID: option}
		}
	}
	i, err := f.gh.CreateIssue(ctx, title, text, labels, typ, fields, milestone)
	if len(fields) != 0 && github.IsRefused(err) {
		// This 4xx refusal means GitHub created nothing, so the second create
		// cannot duplicate the issue. The origin marker detects every other repeat.
		fieldErr = err
		i, err = f.gh.CreateIssue(ctx, title, text, labels, typ, nil, milestone)
	}
	if err != nil {
		return github.Issue{}, err
	}
	if option != "" && (fieldErr != nil || i.FieldOptionByID(fieldID) != option) {
		f.logUnsetPriority(i.Number, option, fieldErr)
	}
	return i, nil
}

func (f *Filer) logUnsetPriority(number int, option string, err error) {
	f.log.Error("issue priority was not set", "issue", number, "field", issue.PriorityField, "option", option, "err", err)
}

// draftPriority is the priority option d is filed with, or "" for none.
func draftPriority(d issue.Draft) string {
	if d.Defect == issue.DefectFailsCheck {
		return issue.PriorityP0
	}
	if !d.KindlingChange {
		return ""
	}
	if len(d.Blocks) > 0 {
		return issue.PriorityP0
	}
	return issue.PriorityP1
}

// DraftText is the title and body of the issue filed for d.
func DraftText(source int, note string, d issue.Draft) (title, body string, err error) {
	marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: source, Key: d.FilingKey(), Generation: d.Generation, SplitDepth: d.SplitDepth})
	if err != nil {
		return "", "", err
	}
	body = issue.Neutralise(d.Body) + "\n\n"
	if d.Workflow != nil {
		// Keep the workflow outside the submitted body's acceptance section
		// and any Markdown fence it leaves open.
		body = d.Workflow.Markdown() + body
	}
	body += fmt.Sprintf("%s\n\n%s\n", note, marker)
	return issue.Neutralise(ledger.OneLine(d.Title, 200)), body, nil
}

// Revision identifies the title and body of an issue filed for a review
// follow-up, so that a later edit shows.
func Revision(title, body string) issue.FiledIssueRevision {
	return issue.FiledIssueRevision{Title: title, Body: tracker.BodyRevision(issue.StripMarkers(body))}
}

// commentDraft gives the matching issue the draft's workflow and Done-when.
// A repeat identifies the display by its destination and the source draft's marker.
func (f *Filer) commentDraft(ctx context.Context, home, source int, d issue.Draft, on github.Issue) error {
	marker, err := issue.EncodeMarker(issue.KindDraft, issue.Origin{For: source, Key: d.Key})
	if err != nil {
		return err
	}
	body := fmt.Sprintf("**A draft of #%d repeats this issue:** %s\n\n", source, issue.Neutralise(ledger.OneLine(d.Title, 200)))
	if home == 0 {
		home = on.Number
		body = fmt.Sprintf("**A repository review draft repeats this issue:** %s\n\n", issue.Neutralise(ledger.OneLine(d.Title, 200)))
	}
	if d.Workflow != nil {
		body += d.Workflow.Markdown()
	}
	body += issue.Neutralise(issue.DoneWhen(d.Body))
	return f.display(ctx, home, func(doc *issue.Document) {
		doc.SetDuplicateDisplay(on.Number, marker, body)
	})
}

func (f *Filer) rememberReviewFiling(home, source int, key string, filing issue.ReviewFiling) error {
	_, err := f.store.Update(home, func(d *issue.Document) bool {
		// A create intent describes the create about to be sent, so it is
		// replaced. A pin stays only while the same match is filed again for
		// the same origin; a closed or changed match is replaced.
		if previous := d.ReviewFilings[source][key]; previous.Matched != 0 && previous.Matched == filing.Matched && previous.Origin.Equal(filing.Origin) {
			return false
		}
		if d.ReviewFilings == nil {
			d.ReviewFilings = map[int]map[string]issue.ReviewFiling{}
		}
		if d.ReviewFilings[source] == nil {
			d.ReviewFilings[source] = map[string]issue.ReviewFiling{}
		}
		d.ReviewFilings[source][key] = filing
		return true
	})
	return err
}
