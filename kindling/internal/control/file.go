package control

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/tracker"
	"github.com/katl-dev/orchestrator/roles"
)

// origin marks an issue kindling filed, and identifies the draft it was filed
// for: the issue or pull request the draft came from, and the key its drafting
// role gave it. Triage once wrote Started in place of a key; key derives the
// key from it.
type origin struct {
	For     int       `json:"for"`
	Key     string    `json:"key,omitempty"`
	Started time.Time `json:"started,omitzero"`
	// Generation counts the triage filings in the chain that produced the
	// issue. Markers written before it existed lack it; see generation.
	Generation int `json:"generation,omitempty"`
}

// generation returns the number of triage filings in the chain that produced
// the issue. A marker without one whose key triage derived from Started was
// filed by triage, so it counts as the first.
func (o origin) generation() int {
	if o.Generation == 0 && strings.HasPrefix(o.key(), "triage-") {
		return 1
	}
	return o.Generation
}

func (o origin) key() string {
	if o.Key != "" {
		return o.Key
	}
	return fmt.Sprintf("triage-%d", o.Started.UnixNano())
}

const (
	draftTask   = "task"
	draftDesign = "design"
	draftSpike  = "spike"
	draftEpic   = "epic"

	labelTask = "kind/task"
	labelEpic = "kind/epic"

	// typeEpic is the issue type of an epic.
	typeEpic = "Epic"

	labelDuplicate = "duplicate"
	labelBug       = "bug"

	doneWhenName    = "Done when"
	doneWhenHeading = "**" + doneWhenName + ":**"

	// Leave space for filing's note and origin marker on generated drafts.
	maxDraftBody = maxCommentBody - 1024

	// recentlyClosed is how long a closed issue still counts as a duplicate of
	// a draft: an older fix would otherwise stop its own regression from being
	// filed.
	recentlyClosed = 30 * 24 * time.Hour

	maxKey = 64
)

var keyRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// draft is one issue to file. It is also a designer's result item and what the
// store keeps for a designer attempt.
type draft struct {
	Key            string   `json:"key"`                    // [a-z0-9]+(-[a-z0-9]+)*, at most 64 characters, unique in the batch
	Title          string   `json:"title"`                  // one line, not empty
	Body           string   `json:"body"`                   // not empty
	Kind           string   `json:"kind"`                   // task, design, spike or epic
	Areas          []string `json:"areas"`                  // each area/<name>
	Parent         int      `json:"parent"`                 // an open epic by number, or 0
	ParentDraft    int      `json:"parent_draft,omitempty"` // one-based index of an earlier draft of kind epic, or 0; not with Parent
	After          []int    `json:"after"`                  // one-based indexes of earlier drafts it waits on
	BlockedBy      []int    `json:"blocked_by"`             // prerequisites, open or closed as completed
	Blocks         []int    `json:"blocks"`                 // open issues that wait on it
	KindlingChange bool     `json:"kindling_change"`        // the draft describes a change that touches kindling/
	// Workflow is a task's intended operator workflow, rendered into the filed
	// body. omitempty keeps it out of drafts that cannot carry one.
	Workflow *roles.OperatorWorkflow `json:"workflow,omitempty"`
	// Defect is one of the defect constants, set only by triage. The json:"-"
	// tag keeps it out of a designer's result and out of the stored
	// draft, so a designer's draft can never carry it.
	Defect    string `json:"-"`
	OriginKey string `json:"-"`
	// Generation is the origin generation of the issue filed for the draft; only
	// triage and closure set it, to the source's plus one.
	Generation int  `json:"-"`
	Distinct   bool `json:"-"` // a split or closure draft requires its own issue
	// NoPlan files a task with labelNoPlan. Set when code files a task whose plan is already settled or unnecessary.
	NoPlan bool `json:"-"`
	// Only reviewFollowUps attaches the stored finding to a filing draft.
	reviewOrigin *reviewFollowUpOrigin
}

func (d draft) originKey() string {
	if d.OriginKey != "" {
		return d.OriginKey
	}
	return d.Key
}

// standing is the issue that stands for a draft.
type standing struct {
	Issue   github.Issue
	Matched bool // an existing issue stands for the draft; nothing was filed
}

// refusal is a step of filing that no retry can carry out. Its caller makes the
// source issue Action needed with it.
type refusal string

func (r refusal) Error() string { return string(r) }

// mergedFilingRefusal uses the ordinary hold path once. After its release a
// second refusal records the terminal outcome for this merged head, leaving
// the source open for manual resolution.
func (s *Kindling) mergedFilingRefusal(ctx context.Context, o observed, r refusal, hold func(Statement) error) error {
	if o.ledger.releasedFilingHold(o.pr.Head.SHA) {
		return s.appendAttempt(ctx, nil, o.issue.Number, Attempt{
			Role: roleKindling, Outcome: outcomeFilingRefused, Head: o.pr.Head.SHA,
			Started: time.Now(), Detail: r.Error(),
		})
	}
	return hold(fixedStatement(causeDrafts, r.Error()))
}

// isEpic reports whether i is an epic: its type says so. The label decides
// nothing.
func isEpic(i github.Issue) bool {
	return i.Type != nil && i.Type.Name == typeEpic
}

// isParent reports whether i is a parent: an epic with a sub-issue. Only a
// parent is decided from its sub-issues and held by them; any other issue with
// sub-issues is worked like one without.
func isParent(i github.Issue) bool {
	return isEpic(i) && i.SubIssues.Total > 0
}

// openIssueByNumber returns issue n, or in problem why it is not an open issue
// of the repository. An error means that is unknown.
func (s *Kindling) openIssueByNumber(ctx context.Context, n int) (i github.Issue, problem string, err error) {
	if i, err = s.gh.Issue(ctx, n); github.IsNotFound(err) {
		return i, fmt.Sprintf("#%d does not exist.", n), nil
	} else if err != nil {
		return i, "", err
	}
	if i.State != "open" || i.PullRequest != nil {
		problem = fmt.Sprintf("#%d is not an open issue.", n)
	}
	return i, problem, nil
}

// originOf returns the origin of an issue kindling opened, or nil.
func (s *Kindling) originOf(i github.Issue) (*origin, error) {
	return findMarker[origin]([]github.Comment{{User: i.User, Body: i.Body}}, s.trusts, kindOrigin)
}

// filingHooks places source-specific transfers inside the same registration
// as the batch. The closing write itself remains with the caller.
type filingHooks struct {
	before       func() error
	verify       func([]standing) error
	destinations []github.Issue
}

// fileDrafts files the drafts of source, and returns in draft order the issue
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
func (s *Kindling) fileDrafts(ctx context.Context, source, home int, note string, drafts []draft, hooks ...filingHooks) (_ []standing, resultErr error) {
	keys := make([]string, len(drafts))
	for k, d := range drafts {
		keys[k] = d.originKey()
	}
	slices.Sort(keys)
	registration := filingBatch{source: source, home: home, key: strings.Join(keys, ",")}
	defer func() {
		var rejected refusal
		if errors.As(resultErr, &rejected) {
			if home > 0 {
				var epic int
				s.placementMu.Lock()
				changed, err := s.store.update(home, func(d *issueDocument) bool {
					if p := d.EpicSplit; p.belongsTo(registration) {
						epic = p.Epic
						p.Refused = true
						p.Refusals++
						p.LastRefusal = rejected.Error()
						return true
					}
					return false
				})
				if err == nil && changed {
					s.wakeSplitWaiters(epic)
				}
				s.placementMu.Unlock()
				if err != nil {
					resultErr = err
					return
				}
			}
			if err := s.store.refuseFiling(registration); err != nil {
				resultErr = err
			}
		}
	}()
	if len(drafts) == 0 && len(hooks) == 0 {
		return nil, nil
	}
	var saved *epicSplit
	var previous *epicSplit
	var reviewFilings map[string]reviewFiling
	var savedStanding map[string]int
	if home > 0 {
		doc, err := s.store.load(home)
		if err != nil {
			return nil, err
		}
		reviewFilings = doc.ReviewFilings[source]
		savedStanding = doc.Filed[source]
		if doc.EpicSplit.belongsTo(registration) {
			saved = doc.EpicSplit
		} else {
			previous = doc.EpicSplit
			for i := len(doc.CompletedEpicSplits) - 1; i >= 0; i-- {
				p := &doc.CompletedEpicSplits[i]
				if p.Source == source && p.Batch == registration.key && !p.Refused {
					saved = p
					break
				}
			}
		}
	}
	var hook filingHooks
	if len(hooks) > 0 {
		hook = hooks[0]
	}
	external, err := s.checkDrafts(ctx, source, drafts)
	if err != nil {
		return nil, err
	}
	all, err := s.gh.Items(ctx, time.Time{})
	if err != nil {
		return nil, err
	}
	known := map[int]github.Issue{}
	for _, i := range all {
		if i.PullRequest == nil {
			known[i.Number] = i
		}
	}
	filedFor := s.filedFor(source, known)
	bindings, err := s.store.filingBindings(registration)
	if err != nil {
		return nil, err
	}
	for key, n := range bindings {
		// The registration can know a creation whose list representation is
		// still missing. Read that issue directly before considering a create.
		i, err := s.gh.Issue(ctx, n)
		if err != nil {
			return nil, err
		}
		known[n], filedFor[key] = i, i
	}

	if home == 0 {
		doc, err := s.store.loadSpread()
		if err != nil {
			return nil, err
		}
		for key, number := range doc.Filed {
			if i, ok := known[number]; ok {
				filedFor[key] = i
			}
		}
	}
	for _, d := range drafts {
		if i, ok := filedFor[d.originKey()]; ok && d.OriginKey != "" && i.State != "open" {
			return nil, refusal(fmt.Sprintf("Draft %q was filed as #%d, which has since closed.", d.Key, i.Number))
		}
	}
	batch := map[string]bool{}
	for _, d := range drafts {
		batch[d.originKey()] = true
	}
	// parents holds each issue's parent as the corpus groups by it. An issue
	// filed for a draft here has the parent the draft resolved to, whether or not
	// it has been put there yet.
	parents := map[int]int{}
	for n, i := range known {
		parents[n] = s.gh.ParentOf(i)
	}
	homeParent := parents[home]
	var defaultParent *github.Issue
	if homeParent != 0 && slices.ContainsFunc(drafts, func(d draft) bool { return d.Parent == 0 && d.ParentDraft == 0 }) {
		p, ok := known[homeParent]
		if !ok || isEpic(p) {
			// A previous close can already be visible on the issue while
			// the corpus still lists it as open.
			if p, _, err = s.openIssueByNumber(ctx, homeParent); err != nil {
				return nil, err
			}
		}
		if p.Number != 0 && (!isEpic(p) || p.State == "open") {
			defaultParent = &p
		}
	}

	stood := make([]standing, len(drafts))
	resolved := make([]*github.Issue, len(drafts))
	now := time.Now()
	notes := make([]string, len(drafts))
	var endpoints []filingEndpoint
	destinations := map[int]bool{} // true for required destinations, false for a default parent
	for _, i := range hook.destinations {
		if isEpic(i) {
			destinations[i.Number] = true
			endpoints = append(endpoints, filingEndpoint{number: i.Number, epic: true})
		}
	}
	// Resolve matches before writing anything. A new parent's temporary
	// negative number cannot match any existing issue or its parent.
	savedPlacements := map[string]epicPlacement{}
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
			placement, ok := savedPlacements[d.originKey()]
			if !ok || len(savedPlacements) != len(drafts) {
				return nil, refusal("The pending epic split's batch changed.")
			}
			resolved[k] = nil
			if placement.Parent != 0 {
				p, err := s.gh.Issue(ctx, placement.Parent)
				if err != nil {
					return nil, err
				}
				resolved[k] = &p
			}
			var i github.Issue
			if placement.Matched {
				var problem string
				i, problem, err = s.openIssueByNumber(ctx, placement.Child)
				if problem != "" {
					return nil, refusal(fmt.Sprintf("The pending epic split's draft %q lost its match. %s", d.Key, problem))
				}
			} else {
				i, err = s.gh.Issue(ctx, placement.Child)
			}
			if err != nil {
				return nil, err
			}
			stood[k] = standing{Issue: i, Matched: placement.Matched}
			if !placement.Matched {
				endpoints = append(endpoints, filingEndpoint{key: d.originKey(), number: i.Number, epic: d.Kind == draftEpic})
			}
			if resolved[k] != nil {
				endpoints = append(endpoints, filingEndpoint{number: placement.Parent, epic: isEpic(*resolved[k])})
				destinations[placement.Parent] = true
			}
			continue
		}
		parent := 0
		if resolved[k] != nil {
			parent = resolved[k].Number
		}

		if parent > 0 {
			if isEpic(*resolved[k]) {
				destinations[parent] = destinations[parent] || d.Parent != 0 || d.ParentDraft != 0
				endpoints = append(endpoints, filingEndpoint{number: parent, epic: true})
			}
		}
		key := d.originKey()
		i, filed := filedFor[key]
		filing := reviewFilings[key]
		var matchedNumber int
		if d.reviewOrigin != nil {
			if filing.Origin.equal(*d.reviewOrigin) {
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
			current, problem, err := s.openIssueByNumber(ctx, matchedNumber)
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
					parents[matchedNumber] = s.gh.ParentOf(current)
				}
				matchedNumber = 0
			}
		}
		if filed && matchedNumber == 0 {
			stood[k] = standing{Issue: i, Matched: home == 0 && !s.ownedByBatch(i, source, batch)}
			if !stood[k].Matched {
				endpoints = append(endpoints, filingEndpoint{key: d.originKey(), number: i.Number, epic: d.Kind == draftEpic})
			} else if isEpic(i) && i.State == "open" {
				destinations[i.Number] = true
				endpoints = append(endpoints, filingEndpoint{number: i.Number, epic: true})
			}
			parents[i.Number] = parent
			continue
		}

		draftNote := note
		if matchedNumber == 0 && !d.Distinct {
			corpus := map[int]github.Issue{}
			for _, i := range all {
				if s.comparableTo(i, d, source, home, parent, now) && !s.ownedByBatch(i, source, batch) {
					corpus[i.Number] = i
				}
			}
			near := func(n int) bool { return parent != 0 && parents[n] == parent }
			// A repeat within the batch is caught by the draft's key, and the
			// drafts of a batch are distinct work, so none is compared with another.
			var ok bool
			matched, ok = duplicateIssue(issues.Text{Title: d.Title, Body: d.Body}, corpus, near)
			if ok && matched.State != "open" {
				draftNote = fmt.Sprintf("%s\n\nThis resembles #%d, closed within the last 30 days, which no longer stands for it.", note, matched.Number)
				matched = github.Issue{} // Only open matches stand.
			}
		}
		if matched.Number != 0 {
			if isEpic(matched) && matched.State == "open" {
				destinations[matched.Number] = true
				endpoints = append(endpoints, filingEndpoint{number: matched.Number, epic: true})
			}
			stood[k] = standing{Issue: matched, Matched: true}
			continue
		}

		notes[k] = draftNote
		stood[k].Issue.Number = -k - 1
		endpoints = append(endpoints, filingEndpoint{key: d.originKey(), epic: d.Kind == draftEpic})
	}

	if saved != nil {
		// Restore closure registrations even if a hold released the original
		// batch's endpoints. Completed groups are recovered by their bindings.
		doc, err := s.store.load(home)
		if err != nil {
			return nil, err
		}
		for _, p := range doc.CompletedEpicSplits {
			if p.Source != source || p.Batch != registration.key || p.Refused {
				continue
			}
			for key, n := range p.Numbers {
				endpoints = append(endpoints, filingEndpoint{key: p.groupKey(key), number: n, epic: true})
			}
		}
	}
	// Finish the previous split before registering its replacement. Applying
	// the split registers its groups under the old batch and can supersede a
	// registration from the same source.
	if previous != nil {
		if err := s.settlePreviousEpicSplit(ctx, registration); err != nil {
			return nil, err
		}
	}
	if err := s.store.registerFiling(registration, endpoints); err != nil {
		return nil, err
	}

	// A close could have won between the initial read and registration.
	// A claimed close excludes us, and a confirmed close is visible here.
	for n, required := range destinations {
		if _, problem, err := s.openIssueByNumber(ctx, n); err != nil {
			return nil, err
		} else if problem != "" {
			// No writes from this pass have taken place.
			if !required {
				// A default parent may have closed before registration. Resolve
				// placement again against the current parent on the next pass.
				return nil, fmt.Errorf("default parent changed: %s", problem)
			}
			return nil, refusal(problem)
		}
	}
	if hook.before != nil {
		if err := hook.before(); err != nil {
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
			if d.reviewOrigin != nil {
				if err := s.store.rememberReviewFiling(home, source, d.originKey(), reviewFiling{
					Origin: *d.reviewOrigin, Matched: matched.Number, Revision: reviewIssueRevision(matched.Title, matched.Body),
				}); err != nil {
					return nil, err
				}
			}
			if home == 0 {
				// Persist the match before publishing its display.
				if err := s.store.editSpread(func(doc *spreadDocument) {
					doc.bind(d.originKey(), matched.Number)
				}); err != nil {
					return nil, err
				}
			}
			if err := s.commentDraft(ctx, home, source, d, matched); err != nil {
				return nil, err
			}
			continue
		}
		if stood[k].Issue.Number > 0 {
			continue
		}
		title, body, err := draftIssueText(source, notes[k], d)
		if err != nil {
			return nil, err
		}
		if d.reviewOrigin != nil {
			if err := s.store.rememberReviewFiling(home, source, d.originKey(), reviewFiling{
				Origin: *d.reviewOrigin, Revision: reviewIssueRevision(title, body),
			}); err != nil {
				return nil, err
			}
		}
		i, err := s.submitDraft(ctx, d, title, body)
		if err != nil {
			return nil, err
		}
		if err := s.store.registerFiling(registration, []filingEndpoint{{key: d.originKey(), number: i.Number, epic: d.Kind == draftEpic}}); err != nil {
			return nil, err
		}
		stood[k] = standing{Issue: i}
	}

	if len(stood) == 0 {
		// A transfer-only closure has no standing issues to bind.
	} else if home == 0 {
		if err := s.store.editSpread(func(doc *spreadDocument) {
			for i, result := range stood {
				doc.bind(drafts[i].originKey(), result.Issue.Number)
			}
		}); err != nil {
			return nil, err
		}
	} else if err := s.store.edit(home, func(d *issueDocument) {
		if d.Filed == nil {
			d.Filed = make(map[int]map[string]int)
		}
		if d.Filed[source] == nil {
			d.Filed[source] = make(map[string]int)
		}
		for i, result := range stood {
			d.Filed[source][drafts[i].originKey()] = result.Issue.Number
		}
	}); err != nil {
		return nil, err
	}

	if err := s.putUnderParents(ctx, registration, drafts, stood, resolved); err != nil {
		return nil, err
	}
	if err := s.linkDrafts(ctx, drafts, stood, external); err != nil {
		return nil, err
	}
	if hook.verify != nil {
		if err := hook.verify(stood); err != nil {
			return nil, err
		}
	}
	verified := make([]int, len(stood))
	for k, st := range stood {
		verified[k] = st.Issue.Number
	}
	epics, err := s.store.finishFiling(registration, verified...)
	if err != nil {
		return nil, err
	}
	for _, n := range epics {
		s.sched.Add(n)
	}
	return stood, nil
}

func (s *Kindling) checkDraftCount(count int) error {
	if limit := s.config().Limits.FiledDrafts; count > limit {
		return refusal(fmt.Sprintf("%d drafts; the limit is %d", count, limit))
	}
	return nil
}

// checkDrafts refuses a batch that cannot be filed, before any write. It returns
// the external issues the drafts name, including completed prerequisites.
func (s *Kindling) checkDrafts(ctx context.Context, source int, drafts []draft) (map[int]github.Issue, error) {
	if err := s.checkDraftCount(len(drafts)); err != nil {
		return nil, err
	}
	external := map[int]github.Issue{}
	read := func(what string, n int, epic, completedOK bool) error {
		i, ok := external[n]
		if !ok {
			var problem string
			var err error
			if i, problem, err = s.openIssueByNumber(ctx, n); err != nil {
				return err
			}
			if problem != "" {
				if !completedOK {
					return refusal(what + ": " + problem)
				}
				if i.State != "closed" || i.StateReason != "completed" || i.PullRequest != nil {
					return refusal(fmt.Sprintf("%s: #%d is not an open issue or one closed as completed", what, n))
				}
			}
			external[n] = i
		}
		// A completed prerequisite in the cache still needs to be open when
		// another reference uses it as a parent or dependant.
		if !completedOK && i.State != "open" {
			return refusal(fmt.Sprintf("%s: #%d must be an open issue.", what, n))
		}
		if epic && !isEpic(i) {
			return refusal(fmt.Sprintf("%s: #%d is not an epic.", what, n))
		}
		return nil
	}

	keys := map[string]bool{}
	for k, d := range drafts {
		what := func(field string) string { return fmt.Sprintf("draft %d (%q), %s", k+1, d.Key, field) }
		bad := func(field, format string, args ...any) error {
			return refusal(what(field) + ": " + fmt.Sprintf(format, args...))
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
		case !slices.Contains([]string{draftTask, draftDesign, draftSpike, draftEpic}, d.Kind):
			return nil, bad("kind", "%q is not task, design, spike or epic", d.Kind)
		case d.Parent != 0 && d.ParentDraft != 0:
			return nil, bad("parent", "names both an issue and a draft")
		case d.ParentDraft < 0 || d.ParentDraft > k:
			return nil, bad("parent_draft", "%d is not an earlier draft", d.ParentDraft)
		case d.ParentDraft != 0 && drafts[d.ParentDraft-1].Kind != draftEpic:
			return nil, bad("parent_draft", "draft %d is not an epic", d.ParentDraft)
		case d.Kind == draftEpic && !hasDoneWhen(d.Body):
			return nil, bad("body", "an epic states a %s", doneWhenHeading)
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

// filedFor returns the issue kindling opened for each draft key of source, open
// or closed. When a race left two, the earlier one stands.
func (s *Kindling) filedFor(source int, known map[int]github.Issue) map[string]github.Issue {
	found := map[string]github.Issue{}
	for _, i := range known {
		// An unreadable marker cannot be one kindling wrote, and must not stop
		// every other filing.
		o, err := s.originOf(i)
		if err != nil || o == nil || o.For != source {
			continue
		}
		if have, ok := found[o.key()]; !ok || i.Number < have.Number {
			found[o.key()] = i
		}
	}
	return found
}

// duplicateIssue prefers an open strong match. A closed issue cannot stand
// for new work, but its resemblance can be reported when no open issue matches.
func duplicateIssue(text issues.Text, corpus map[int]github.Issue, near func(int) bool) (github.Issue, bool) {
	open, recent := map[int]issues.Text{}, map[int]issues.Text{}
	for n, i := range corpus {
		if i.State == "open" {
			open[n] = issueText(i)
		} else {
			recent[n] = issueText(i)
		}
	}
	if m, ok := issues.Duplicate(text, open, near); ok {
		return corpus[m.Number], true
	}
	if m, ok := issues.Duplicate(text, recent, near); ok {
		return corpus[m.Number], true
	}
	return github.Issue{}, false
}

// comparableTo reports whether issue i may be compared with draft d: an admitted
// author's, open or recently closed, of the same epic-ness, and none of the
// source, home, the draft's parent and the issues it names in blocked_by or blocks.
func (s *Kindling) comparableTo(i github.Issue, d draft, source, home, parent int, now time.Time) bool {
	switch {
	case i.PullRequest != nil, i.Number == source, i.Number == home, i.Number == parent:
		return false
	case slices.Contains(d.BlockedBy, i.Number), slices.Contains(d.Blocks, i.Number):
		return false
	case !s.trusts(i.User.Login):
		return false
	case i.State != "open" && (i.ClosedAt == nil || now.Sub(*i.ClosedAt) > recentlyClosed):
		return false
	}
	return isEpic(i) == (d.Kind == draftEpic)
}

// ownedByBatch reports whether i was filed for a draft of this batch. Leaving
// those out gives a repeated pass the corpus each draft had the first time,
// and keeps the drafts of a batch from being compared with one another.
func (s *Kindling) ownedByBatch(i github.Issue, source int, batch map[string]bool) bool {
	o, err := s.originOf(i)
	return err == nil && o != nil && o.For == source && batch[o.key()]
}

func issueText(i github.Issue) issues.Text {
	return issues.Text{Title: i.Title, Body: stripMarkers(i.Body)}
}

// commentDraft gives the matching issue the draft's workflow and Done-when.
// A repeat identifies the display by its destination and the source draft's marker.
func (s *Kindling) commentDraft(ctx context.Context, home, source int, d draft, on github.Issue) error {
	marker, err := encodeMarker(kindDraft, origin{For: source, Key: d.Key})
	if err != nil {
		return err
	}
	body := fmt.Sprintf("**A draft of #%d repeats this issue:** %s\n\n", source, neutralise(oneLine(d.Title, 200)))
	if home == 0 {
		home = on.Number
		body = fmt.Sprintf("**A repository review draft repeats this issue:** %s\n\n", neutralise(oneLine(d.Title, 200)))
	}
	if d.Workflow != nil {
		body += d.Workflow.Markdown()
	}
	body += neutralise(doneWhen(d.Body))
	return s.recordDisplay(ctx, home, func(doc *issueDocument) {
		doc.setDuplicateDisplay(on.Number, marker, body)
	})
}

func (doc *issueDocument) setDuplicateDisplay(destination int, marker, body string) {
	for i := range doc.Duplicates {
		d := &doc.Duplicates[i]
		if d.Destination == destination && d.Marker == marker {
			if d.Body != body {
				d.Body, d.Pending = body, true
			}
			return
		}
	}
	doc.Duplicates = append(doc.Duplicates, display{Destination: destination, Marker: marker, Body: body, Pending: true})
}

// doneWhen renders the acceptance section, or the whole body when it lacks
// acceptance criteria.
func doneWhen(body string) string {
	if text, ok := issues.Section(body, doneWhenName); ok {
		return doneWhenHeading + text
	}
	return strings.TrimSpace(body)
}

// hasDoneWhen reports whether body has acceptance criteria.
func hasDoneWhen(body string) bool {
	return issues.HasSection(body, doneWhenName)
}

func draftIssueText(source int, note string, d draft) (title, body string, err error) {
	marker, err := encodeMarker(kindOrigin, origin{For: source, Key: d.originKey(), Generation: d.Generation})
	if err != nil {
		return "", "", err
	}
	body = neutralise(d.Body) + "\n\n"
	if d.Workflow != nil {
		// Keep the workflow outside the submitted body's acceptance section
		// and any Markdown fence it leaves open.
		body = d.Workflow.Markdown() + body
	}
	body += fmt.Sprintf("%s\n\n%s\n", note, marker)
	return neutralise(oneLine(d.Title, 200)), body, nil
}

func reviewIssueRevision(title, body string) filedIssueRevision {
	return filedIssueRevision{Title: title, Body: tracker.BodyRevision(stripMarkers(body))}
}

// createDraft opens the issue for d. A repeat is detected by the next pass,
// which finds the origin marker in the issue kindling authored.
func (s *Kindling) createDraft(ctx context.Context, source int, note string, d draft) (github.Issue, error) {
	title, text, err := draftIssueText(source, note, d)
	if err != nil {
		return github.Issue{}, err
	}
	return s.submitDraft(ctx, d, title, text)
}

func (s *Kindling) submitDraft(ctx context.Context, d draft, title, text string) (github.Issue, error) {
	var labels []string
	typ := ""
	switch d.Kind {
	case draftTask:
		labels = append([]string{labelTask}, s.config().Issues.Labels...)
		if d.NoPlan {
			labels = append(labels, labelNoPlan)
		}
	case draftDesign:
		labels = []string{s.config().Issues.DesignLabel}
	case draftSpike:
		labels = []string{s.config().Issues.SpikeLabel}
	case draftEpic:
		labels, typ = []string{labelEpic}, typeEpic
	}
	// Labels and priority ride on the create, whose repeat the origin marker
	// detects. An issue that already stands for the draft keeps both.
	if d.Defect == defectMerged || d.Defect == defectFailsCheck {
		labels = append(labels, labelBug)
	}
	labels = slices.DeleteFunc(slices.Concat(labels, d.Areas), func(l string) bool {
		return l == labelActionNeeded || l == labelDuplicate || strings.HasPrefix(l, labelPriorityPrefix)
	})
	slices.Sort(labels)
	labels = slices.Compact(labels)
	option := priorityOptions[s.draftPriority(d)]
	var fields map[int64]string
	var fieldID int64
	var fieldErr error
	if option != "" {
		fieldID, fieldErr = s.gh.SingleSelectFieldID(ctx, priorityField, option)
		if fieldErr == nil {
			fields = map[int64]string{fieldID: option}
		}
	}
	i, err := s.gh.CreateIssue(ctx, title, text, labels, typ, fields)
	if len(fields) != 0 && github.IsRefused(err) {
		// This 4xx refusal means GitHub created nothing, so the second create
		// cannot duplicate the issue. The origin marker detects every other repeat.
		fieldErr = err
		i, err = s.gh.CreateIssue(ctx, title, text, labels, typ, nil)
	}
	if err != nil {
		return github.Issue{}, err
	}
	if option != "" && (fieldErr != nil || i.FieldOptionByID(fieldID) != option) {
		s.logUnsetPriority(i.Number, option, fieldErr)
	}
	return i, nil
}

func (s *Kindling) logUnsetPriority(number int, option string, err error) {
	s.log.Error("issue priority was not set", "issue", number, "field", priorityField, "option", option, "err", err)
}

func (s *Kindling) draftPriority(d draft) priority {
	if d.Defect == defectFailsCheck {
		return p0
	}
	if !d.KindlingChange {
		return unprioritised
	}
	if len(d.Blocks) > 0 {
		return p0
	}
	return p1
}

func (s *Kindling) settlePreviousEpicSplit(ctx context.Context, batch filingBatch) error {
	s.placementMu.Lock()
	defer s.placementMu.Unlock()
	doc, err := s.store.load(batch.home)
	if err != nil {
		return err
	}
	p := doc.EpicSplit
	switch {
	case p == nil || p.belongsTo(batch):
		return nil
	case !p.Refused:
		return refusal("An interrupted epic split belongs to another filing.")
	case p.Applying:
		if err := s.finishAbandonedSplit(ctx, batch.home, p); err != nil {
			return err
		}
	default:
		// A repeat finds the unapplied reservation already cleared.
		if err := s.store.edit(batch.home, func(d *issueDocument) { d.archiveEpicSplit(true) }); err != nil {
			return err
		}
	}
	s.wakeSplitWaiters(p.Epic)
	return nil
}

// putUnderParents makes each issue filed for a draft a sub-issue of the parent
// the draft resolved to, and reads each one it added back. An issue that
// already has a parent keeps it, since someone placed it there, and a matched
// issue is not changed.
func (s *Kindling) putUnderParents(ctx context.Context, batch filingBatch, drafts []draft, stood []standing, resolved []*github.Issue) error {
	s.placementMu.Lock()
	defer s.placementMu.Unlock()
	splits, err := s.store.epicSplits()
	if err != nil {
		return err
	}
	active := splits[batch.home]
	if active != nil && !active.belongsTo(batch) {
		return errEpicSplitPending
	}

	// Complete all placements at one epic before reserving another.
	var order []int
	parents := map[int][]int{}
	var parentOrder []int
	for k, parent := range resolved {
		if parent == nil || stood[k].Matched || parent.Number == stood[k].Issue.Number {
			continue
		}
		if _, exists := parents[parent.Number]; !exists {
			parentOrder = append(parentOrder, parent.Number)
		}
		parents[parent.Number] = append(parents[parent.Number], k)
	}
	if active != nil {
		// Settle the exact interrupted placement first, even if another child
		// of this batch was moved or detached while the decision ran.
		var remaining []int
		for _, k := range parents[active.Epic] {
			if drafts[k].originKey() == active.Key {
				order = append(order, k)
			} else {
				remaining = append(remaining, k)
			}
		}
		if len(order) == 0 {
			return refusal("The interrupted epic split's pending placement changed.")
		}
		order = append(order, remaining...)
	}
	for _, parent := range parentOrder {
		if active == nil || parent != active.Epic {
			order = append(order, parents[parent]...)
		}
	}
	for _, k := range order {
		st, parent := stood[k], resolved[k]
		pending := active != nil && active.Key == drafts[k].originKey()
		child, err := s.gh.Issue(ctx, st.Issue.Number)
		if err != nil {
			return err
		}
		unattached := s.gh.ParentOf(child) == 0 && child.ParentURL == ""
		if unattached || pending && active.Applying {
			for home, split := range splits {
				if split.Epic != parent.Number || home == batch.home {
					continue
				}
				if !split.Refused {
					if s.splitWaiters == nil {
						s.splitWaiters = map[int]map[int]bool{}
					}
					if s.splitWaiters[parent.Number] == nil {
						s.splitWaiters[parent.Number] = map[int]bool{}
					}
					s.splitWaiters[parent.Number][batch.home] = true
					return errEpicSplitPending
				}
				if split.Applying {
					if err := s.finishAbandonedSplit(ctx, home, split); err != nil {
						return err
					}
					delete(splits, home)
					s.wakeSplitWaiters(parent.Number)
				}
			}
		}
		if pending && (active.Applying || unattached) {
			if err := s.applyEpicSplit(ctx, batch, active); err != nil {
				return err
			}
			child, err = s.gh.Issue(ctx, child.Number)
			if err != nil {
				return err
			}
			unattached = s.gh.ParentOf(child) == 0 && child.ParentURL == ""
		}
		if unattached {
			members, err := s.tryParentPlacement(ctx, child, parent.Number)
			if err != nil {
				return err
			}
			if members != nil {
				const stillFull = refusal("The epic is still full after its recorded split.")
				if pending {
					return stillFull
				}
				if batch.home != 0 {
					doc, err := s.store.load(batch.home)
					if err != nil {
						return err
					}
					// The completed split used this pending child's one split.
					if doc.completedEpicSplit(batch, parent.Number, drafts[k].originKey()) {
						return stillFull
					}
				}
				return s.requestEpicSplit(ctx, batch, drafts, stood, resolved, k, parent.Number, members)
			}
		}
		if pending {
			// A repeat finds the completed placement and no active reservation.
			if err := s.store.edit(batch.home, func(d *issueDocument) { d.archiveEpicSplit(false) }); err != nil {
				return err
			}
			s.wakeSplitWaiters(active.Epic)
			delete(splits, batch.home)
			active = nil
		}
	}
	return nil
}

// wakeSplitWaiters runs with placementMu held. A filing that still finds a
// reservation registers again.
func (s *Kindling) wakeSplitWaiters(epic int) {
	for home := range s.splitWaiters[epic] {
		s.sched.Add(home)
	}
	delete(s.splitWaiters, epic)
}

// tryParentPlacement returns the complete membership when a new child will
// not fit, including when a competing write takes the last place. An attached
// child takes no place. The caller has just read its parent.
func (s *Kindling) tryParentPlacement(ctx context.Context, child github.Issue, parent int) ([]github.Issue, error) {
	if members, err := s.parentCapacity(ctx, child, parent); err != nil || members != nil {
		return members, err
	}
	// The fresh parent observation detects a repeat.
	writeErr := s.gh.AddSubIssue(ctx, parent, child.ID)
	if writeErr != nil && !github.IsRefused(writeErr) {
		return nil, writeErr
	}
	child, err := s.gh.Issue(ctx, child.Number)
	if err != nil {
		return nil, err
	}
	if s.gh.ParentOf(child) == parent {
		return nil, nil
	}
	if writeErr == nil {
		return nil, fmt.Errorf("#%d is not yet recorded as a sub-issue of #%d", child.Number, parent)
	}
	if s.gh.ParentOf(child) != 0 || child.ParentURL != "" {
		return nil, nil
	}
	members, err := s.parentCapacity(ctx, child, parent)
	if err != nil || members != nil {
		return members, err
	}
	return nil, refusal(fmt.Sprintf("GitHub refused placing #%d under #%d: %v", child.Number, parent, writeErr))
}

// parentCapacity counts every direct relation, with a stale parent read
// distinguished from a child that requires a new place.
func (s *Kindling) parentCapacity(ctx context.Context, child github.Issue, parent int) ([]github.Issue, error) {
	members, err := s.gh.SubIssues(ctx, parent)
	if err != nil {
		return nil, err
	}
	settled, fits := issues.RelationCapacity(s.issueRefs(members), s.issueRef(child))
	if settled {
		return nil, fmt.Errorf("#%d is listed under #%d but its parent is not yet visible", child.Number, parent)
	}
	if !fits {
		return members, nil
	}
	return nil, nil
}

// link records that waiting is blocked by blocker.
type link struct{ waiting, blocker github.Issue }

// linkDrafts records what each draft waits on and what waits on it, and reads
// every link back. A link with a closed issue at either end blocks nothing and
// is dropped, and so is one from an issue to itself, which a match can produce.
func (s *Kindling) linkDrafts(ctx context.Context, drafts []draft, stood []standing, external map[int]github.Issue) error {
	var links []link
	for k, d := range drafts {
		this := stood[k].Issue
		for _, a := range d.After {
			links = append(links, link{this, stood[a-1].Issue})
		}
		for _, n := range d.BlockedBy {
			links = append(links, link{this, external[n]})
		}
		for _, n := range d.Blocks {
			links = append(links, link{external[n], this})
		}
	}
	return s.applyLinks(ctx, links)
}

func (s *Kindling) applyLinks(ctx context.Context, links []link) error {
	links = slices.DeleteFunc(links, func(l link) bool {
		return l.waiting.ID == l.blocker.ID || l.waiting.State != "open" || l.blocker.State != "open"
	})
	seen := map[[2]int64]bool{}
	links = slices.DeleteFunc(links, func(l link) bool {
		key := [2]int64{l.waiting.ID, l.blocker.ID}
		repeat := seen[key]
		seen[key] = true
		return repeat
	})

	prior := map[int64][]github.Issue{}
	for _, l := range links {
		if err := s.addLink(ctx, l, prior); err != nil {
			return err
		}
		// GitHub may not show an earlier write to the next reachability walk.
		prior[l.waiting.ID] = append(prior[l.waiting.ID], l.blocker)
	}
	// An accepted write is not proof of a link.
	for _, l := range links {
		linked, err := s.linked(ctx, l)
		if err != nil {
			return err
		}
		if !linked {
			return fmt.Errorf("#%d is not yet recorded as blocked by #%d", l.waiting.Number, l.blocker.Number)
		}
	}
	return nil
}

// linked reports whether GitHub records l. Issue IDs are compared, since a
// blocker may be another repository's issue with the same number.
func (s *Kindling) linked(ctx context.Context, l link) (bool, error) {
	blockers, err := s.gh.BlockedBy(ctx, l.waiting.Number)
	return slices.ContainsFunc(blockers, func(b github.Issue) bool { return b.ID == l.blocker.ID }), err
}

// addLink records l unless GitHub already does, which detects a repeat, and
// refuses a link that would close a cycle.
func (s *Kindling) addLink(ctx context.Context, l link, prior map[int64][]github.Issue) error {
	return s.addLinks(ctx, []link{l}, prior)
}

// addLinks checks the whole set before writing any link. All links in a
// multi-link set have the same waiting issue, so each cycle check is independent.
func (s *Kindling) addLinks(ctx context.Context, links []link, prior map[int64][]github.Issue) error {
	var pending []link
	planned := make(map[int64][]github.Issue, len(prior))
	for id, blockers := range prior {
		planned[id] = slices.Clone(blockers)
	}
	for _, l := range links {
		add, err := s.checkLink(ctx, l, planned)
		if err != nil {
			return err
		}
		if add {
			pending = append(pending, l)
			planned[l.waiting.ID] = append(planned[l.waiting.ID], l.blocker)
		}
	}
	for _, l := range pending {
		// checkLink observes any write from an earlier pass.
		err := s.gh.AddBlockedBy(ctx, l.waiting.Number, l.blocker.ID)
		s.dependencyWrites.Add(1) // The link may have landed even if the response was lost.
		if err != nil {
			if !github.IsRefused(err) {
				return err
			}
			// A racing write may have installed the link or used the last place.
			blockers, readErr := s.gh.BlockedBy(ctx, l.waiting.Number)
			if readErr != nil {
				return readErr
			}
			settled, capacityErr := s.linkCapacity(l, blockers, nil)
			if settled {
				continue
			}
			if capacityErr != nil {
				return capacityErr
			}
			return refusal(fmt.Sprintf("#%d cannot be recorded as blocked by #%d: GitHub refused the link (%d blockers, limit %d): %v",
				l.waiting.Number, l.blocker.Number, len(blockers), issues.RelationLimit, err))
		}
	}
	return nil
}

func (s *Kindling) checkLink(ctx context.Context, l link, prior map[int64][]github.Issue) (bool, error) {
	blockers, err := s.gh.BlockedBy(ctx, l.waiting.Number)
	if err != nil {
		return false, err
	}
	if settled, err := s.linkCapacity(l, blockers, prior[l.waiting.ID]); settled || err != nil {
		return false, err
	}
	what := fmt.Sprintf("#%d cannot be recorded as blocked by #%d", l.waiting.Number, l.blocker.Number)
	cycle, err := s.reaches(ctx, l.blocker, l.waiting, prior)
	if err != nil {
		return false, fmt.Errorf("%s: %w", what, err)
	}
	if cycle {
		return false, refusal(fmt.Sprintf("%s: it would close a cycle, since #%d already waits on #%d, directly or through an epic", what, l.blocker.Number, l.waiting.Number))
	}
	return true, nil
}

func (s *Kindling) issueRef(i github.Issue) issues.IssueRef {
	return issues.IssueRef{Number: i.Number, Repository: s.gh.RepositoryOf(i)}
}

func (s *Kindling) issueRefs(members []github.Issue) []issues.IssueRef {
	refs := make([]issues.IssueRef, len(members))
	for i, member := range members {
		refs[i] = s.issueRef(member)
	}
	return refs
}

// linkCapacity counts the full relation, including closed blockers and earlier
// additions that may be absent from the live read. A visible addition counts
// only once.
func (s *Kindling) linkCapacity(l link, blockers, prior []github.Issue) (bool, error) {
	var relations []issues.IssueRef
	for _, b := range slices.Concat(blockers, prior) {
		r := s.issueRef(b)
		if !slices.Contains(relations, r) {
			relations = append(relations, r)
		}
	}
	settled, fits := issues.RelationCapacity(relations, s.issueRef(l.blocker))
	if !fits {
		return false, refusal(fmt.Sprintf("#%d cannot be recorded as blocked by #%d: %d blockers, limit %d",
			l.waiting.Number, l.blocker.Number, len(relations), issues.RelationLimit))
	}
	return settled, nil
}

// removeLink removes l unless GitHub no longer records it, which detects a
// repeat.
func (s *Kindling) removeLink(ctx context.Context, l link) error {
	if linked, err := s.linked(ctx, l); err != nil || !linked {
		return err
	}
	if err := s.gh.RemoveBlockedBy(ctx, l.waiting.Number, l.blocker.ID); err != nil {
		return err
	}
	// A cycle check that still saw the link would refuse a valid one.
	linked, err := s.linked(ctx, l)
	if err == nil && linked {
		err = fmt.Errorf("#%d is still recorded as blocked by #%d", l.waiting.Number, l.blocker.Number)
	}
	return err
}

// reaches walks the open waits of from, including inherited blockers, epic
// sub-issues, earlier batch links and recorded waits that GitHub's dependency
// read may omit while it catches up.
func (s *Kindling) reaches(ctx context.Context, from, target github.Issue, prior map[int64][]github.Issue) (bool, error) {
	byID := map[int64]github.Issue{from.ID: from}
	memo := map[int]ancestor{}
	return issues.Reaches(from.ID, target.ID, func(id int64) ([]int64, error) {
		i := byID[id]
		node, ok := memo[i.Number]
		var err error
		if !ok {
			node.issue, node.blockers, err = s.gh.IssueGraph(ctx, i.Number)
			if err != nil && !github.IsNotFound(err) {
				return nil, err
			}
		}
		if err != nil || node.issue.ID != id {
			return nil, refusal(fmt.Sprintf("cannot check the open blockers of #%d (issue ID %d) in this repository", i.Number, id))
		}
		memo[i.Number] = node
		ancestors, err := s.lineage(ctx, node.issue.Parent, memo)
		if err != nil {
			return nil, err
		}
		blockers := slices.Concat(node.blockers, prior[id])
		for _, a := range ancestors {
			blockers = append(blockers, a.blockers...)
		}
		if node.issue.State == "open" && isParent(node.issue) {
			children, err := s.gh.SubIssues(ctx, i.Number)
			if err != nil {
				return nil, err
			}
			blockers = append(blockers, slices.DeleteFunc(children, func(child github.Issue) bool { return child.State != "open" })...)
		}
		// GitHub's read can omit a wait kindling recorded, so the recorded
		// waits still held count too. A recorded blocker that is not open is
		// dropped, as GitHub's read would have dropped it.
		doc, err := s.store.load(i.Number)
		if err != nil {
			return nil, err
		}
		for _, n := range doc.Ledger.heldBlockers() {
			if slices.ContainsFunc(blockers, func(b github.Issue) bool { return b.Number == n }) {
				continue
			}
			b, err := s.recordedIssue(ctx, n)
			if err != nil {
				return nil, fmt.Errorf("read recorded blocker #%d of #%d: %w", n, i.Number, err)
			}
			if b.State == "open" {
				blockers = append(blockers, b)
			}
		}
		var ids []int64
		seen := map[int64]bool{}
		for _, b := range blockers {
			if !seen[b.ID] {
				seen[b.ID] = true
				ids = append(ids, b.ID)
				byID[b.ID] = b
			}
		}
		return ids, nil
	})
}
