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
	Accepts        bool     `json:"accepts"`                // the task that accepts its parent epic; kindling writes the Accepts line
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
// A refusal means no retry can carry the batch out. Any other error is retried
// by repeating the call, which is safe: each step looks for its own earlier
// effect first, and the corpus each draft is compared with does not depend on
// what an earlier pass filed.
func (s *Kindling) fileDrafts(ctx context.Context, source, home int, note string, drafts []draft, hooks ...filingHooks) (_ []standing, resultErr error) {
	if len(drafts) == 0 && len(hooks) == 0 {
		return nil, nil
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
	keys := make([]string, len(drafts))
	for k, d := range drafts {
		keys[k] = d.originKey()
	}
	slices.Sort(keys)
	registration := filingBatch{source: source, home: home, key: strings.Join(keys, ",")}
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
		if i, ok := filedFor[d.originKey()]; ok {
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
		if !d.Distinct {
			corpus := map[int]github.Issue{}
			for _, i := range all {
				if s.comparableTo(i, d, source, home, parent, now) && !s.ownedByBatch(i, source, batch) {
					corpus[i.Number] = i
				}
			}
			near := func(n int) bool { return parent != 0 && parents[n] == parent }
			// A repeat within the batch is caught by the draft's key, and the
			// drafts of a batch are distinct work, so none is compared with another.
			matched, ok := duplicateIssue(issues.Text{Title: d.Title, Body: d.Body}, corpus, near)
			if ok && matched.State == "open" {
				if isEpic(matched) {
					destinations[matched.Number] = true
					endpoints = append(endpoints, filingEndpoint{number: matched.Number, epic: true})
				}
				stood[k] = standing{Issue: matched, Matched: true}
				continue
			}
			if ok {
				draftNote = fmt.Sprintf("%s\n\nThis resembles #%d, closed within the last 30 days, which no longer stands for it.", note, matched.Number)
			}
		}

		notes[k] = draftNote
		stood[k].Issue.Number = -k - 1
		endpoints = append(endpoints, filingEndpoint{key: d.originKey(), epic: d.Kind == draftEpic})
	}

	fresh, err := s.store.registerFiling(registration, endpoints)
	if err != nil {
		return nil, err
	}
	// A final refusal may release the endpoints once no partial placement
	// remains. An interrupted placement or a source-specific transfer whose
	// verification has not succeeded keeps its registration.
	writing, placed := false, false
	defer func() {
		var rejected refusal
		if errors.As(resultErr, &rejected) && (placed && hook.verify == nil || fresh && !writing) {
			if err := s.store.refuseFiling(registration, placed); err != nil {
				resultErr = err
			}
		}
	}()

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
	// The preparation hook may make more than one write. A refusal after
	// one of them must retain the registration until the transfer settles.
	writing = true
	if hook.before != nil {
		if err := hook.before(); err != nil {
			return nil, err
		}
	}
	for k, d := range drafts {
		if d.ParentDraft != 0 {
			p := stood[d.ParentDraft-1].Issue
			resolved[k] = &p
		}
		if stood[k].Matched {
			matched := stood[k].Issue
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
		parent := 0
		if resolved[k] != nil {
			parent = resolved[k].Number
		}
		i, err := s.createDraft(ctx, source, notes[k], d, parent, external)
		if err != nil {
			return nil, err
		}
		if _, err := s.store.registerFiling(registration, []filingEndpoint{{key: d.originKey(), number: i.Number, epic: d.Kind == draftEpic}}); err != nil {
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

	if err := s.putUnderParents(ctx, stood, resolved, known); err != nil {
		return nil, err
	}
	placed = true
	if err := s.linkDrafts(ctx, drafts, stood, resolved, external); err != nil {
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
		s.queue.add(n)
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
	accepting := map[acceptor]bool{}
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
		case d.Accepts && d.Kind != draftTask:
			return nil, bad("accepts", "only a task accepts its parent epic")
		case d.Accepts && d.Parent == 0 && d.ParentDraft == 0:
			return nil, bad("accepts", "needs a parent or a parent_draft that is an epic")
		case d.Accepts && accepting[acceptor{d.Parent, d.ParentDraft}]:
			return nil, bad("accepts", "the epic already has an acceptance task in this batch")
		case d.Kind == draftEpic && !hasDoneWhen(d.Body):
			return nil, bad("body", "an epic states a %s", doneWhenHeading)
		}
		if d.Accepts {
			accepting[acceptor{d.Parent, d.ParentDraft}] = true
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
	// Kindling links every draft under an epic as blocking its acceptance task,
	// so an epic filed without one would be reported by the epic pass.
	for k, d := range drafts {
		if d.Kind == draftEpic && !accepting[acceptor{0, k + 1}] {
			return nil, refusal(fmt.Sprintf("draft %d (%q), body: an epic comes with an acceptance task in the same batch, a task with accepts set and this epic as its parent_draft", k+1, d.Key))
		}
	}
	return external, nil
}

// acceptor names the epic a draft accepts: an open issue, or the one-based
// position of an epic draft.
type acceptor struct{ issue, draft int }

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

// createDraft opens the issue for d, which resolved to the parent numbered
// parent. A repeat is detected by the next pass, which finds the origin marker
// in the issue kindling authored.
func (s *Kindling) createDraft(ctx context.Context, source int, note string, d draft, parent int, external map[int]github.Issue) (github.Issue, error) {
	marker, err := encodeMarker(kindOrigin, origin{For: source, Key: d.originKey(), Generation: d.Generation})
	if err != nil {
		return github.Issue{}, err
	}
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
	text := neutralise(d.Body) + "\n\n"
	if d.Workflow != nil {
		// Keep the workflow outside the submitted body's acceptance section
		// and any Markdown fence it leaves open.
		text = d.Workflow.Markdown() + text
	}
	if d.Accepts {
		// The designer cannot know the number of an epic drafted in the same
		// batch, so kindling writes the line that acceptsRE reads.
		text += fmt.Sprintf("**Accepts:** #%d\n\n", parent)
	}
	text += fmt.Sprintf("%s\n\n%s\n", note, marker)
	option := priorityOptions[s.draftPriority(d, external)]
	var fields map[int64]string
	var fieldID int64
	var fieldErr error
	if option != "" {
		fieldID, fieldErr = s.gh.SingleSelectFieldID(ctx, priorityField, option)
		if fieldErr == nil {
			fields = map[int64]string{fieldID: option}
		}
	}
	title := neutralise(oneLine(d.Title, 200))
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

func (s *Kindling) draftPriority(d draft, external map[int]github.Issue) priority {
	if d.Defect == defectFailsCheck {
		return p0
	}
	if !d.KindlingChange {
		return unprioritised
	}
	for _, n := range d.Blocks {
		i := external[n]
		parent := s.gh.ParentOf(i)
		if parent == 0 || !acceptsRE(parent).MatchString(i.Body) {
			return p0
		}
	}
	return p1
}

// putUnderParents makes each issue filed for a draft a sub-issue of the parent
// the draft resolved to, and reads each one it added back. An issue that
// already has a parent keeps it, since someone placed it there, and a matched
// issue is not changed.
func (s *Kindling) putUnderParents(ctx context.Context, stood []standing, resolved []*github.Issue, known map[int]github.Issue) error {
	type placement struct{ child, parent int }
	var added []placement
	for k, st := range stood {
		parent := resolved[k]
		if st.Matched || parent == nil || parent.Number == st.Issue.Number {
			continue
		}
		// An issue the pass created is not in known, and has no parent yet. A
		// repeat finds the parent GitHub already records and adds nothing.
		if listed, ok := known[st.Issue.Number]; ok && s.gh.ParentOf(listed) != 0 {
			continue
		}
		if err := s.gh.AddSubIssue(ctx, parent.Number, st.Issue.ID); err != nil {
			return err
		}
		added = append(added, placement{st.Issue.Number, parent.Number})
	}
	// An accepted write is not proof of a parent.
	for _, p := range added {
		i, err := s.gh.Issue(ctx, p.child)
		if err != nil {
			return err
		}
		if got := s.gh.ParentOf(i); got != p.parent {
			return fmt.Errorf("#%d is not yet recorded as a sub-issue of #%d", p.child, p.parent)
		}
	}
	return nil
}

// link records that waiting is blocked by blocker.
type link struct{ waiting, blocker github.Issue }

// linkDrafts records what each draft waits on and what waits on it, and reads
// every link back. A link with a closed issue at either end blocks nothing and
// is dropped, and so is one from an issue to itself, which a match can produce.
func (s *Kindling) linkDrafts(ctx context.Context, drafts []draft, stood []standing, resolved []*github.Issue, external map[int]github.Issue) error {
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
	acceptance, err := s.acceptanceLinks(ctx, drafts, stood, resolved)
	if err != nil {
		return err
	}
	return s.applyLinks(ctx, append(links, acceptance...))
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

// acceptanceLinks makes each issue filed for a draft under an epic block that
// epic's acceptance task, so the task closes after every draft under the epic,
// in this batch or an earlier one. The acceptance task is the one the batch
// files for the epic, or else the lowest-numbered open sub-issue of the epic
// that names it in an Accepts line; an epic with neither gets no link, which
// the epic pass reports. A matched issue gets none, since it may sit under
// another parent. addLink decides whether a link is already recorded.
func (s *Kindling) acceptanceLinks(ctx context.Context, drafts []draft, stood []standing, resolved []*github.Issue) ([]link, error) {
	accepting := map[int]github.Issue{} // by the number of the epic accepted
	for k, d := range drafts {
		if d.Accepts && resolved[k] != nil {
			accepting[resolved[k].Number] = stood[k].Issue
		}
	}
	read := map[int]bool{}
	found := map[int]github.Issue{} // the acceptance task of each epic read
	acceptanceOf := func(epic int) (github.Issue, bool, error) {
		if a, ok := accepting[epic]; ok {
			return a, true, nil
		}
		if !read[epic] {
			subs, err := s.gh.SubIssues(ctx, epic)
			if err != nil {
				return github.Issue{}, false, err
			}
			read[epic] = true
			re := acceptsRE(epic)
			for _, sub := range subs {
				if have, ok := found[epic]; sub.State == "open" && re.MatchString(sub.Body) && (!ok || sub.Number < have.Number) {
					found[epic] = sub
				}
			}
		}
		a, ok := found[epic]
		return a, ok, nil
	}

	var links []link
	for k, d := range drafts {
		parent := resolved[k]
		if stood[k].Matched || parent == nil {
			continue
		}
		// An epic filed for a draft of the batch counts whatever type its
		// creation answer carries.
		if !isEpic(*parent) && (d.ParentDraft == 0 || drafts[d.ParentDraft-1].Kind != draftEpic) {
			continue
		}
		a, ok, err := acceptanceOf(parent.Number)
		if err != nil {
			return nil, err
		}
		if ok {
			links = append(links, link{a, stood[k].Issue})
		}
	}
	return links, nil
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
	for _, l := range links {
		add, err := s.checkLink(ctx, l, prior)
		if err != nil {
			return err
		}
		if add {
			pending = append(pending, l)
		}
	}
	for _, l := range pending {
		// checkLink observes any write from an earlier pass.
		if err := s.gh.AddBlockedBy(ctx, l.waiting.Number, l.blocker.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Kindling) checkLink(ctx context.Context, l link, prior map[int64][]github.Issue) (bool, error) {
	if linked, err := s.linked(ctx, l); err != nil || linked {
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
