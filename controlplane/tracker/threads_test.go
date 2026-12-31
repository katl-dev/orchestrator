package tracker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/tracker"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/internal/apitransport"
)

const (
	maintainer = 17
	outsider   = 99
	app        = 42
	readyLabel = "private-ready-label"
)

type trackerPolicy struct {
	*admission.Admitter
	listed atomic.Pointer[admission.Admitter]
}

func (p *trackerPolicy) ListedMaterial(ctx context.Context, issues map[int]github.Issue, ready string, prs []admission.ListedPR) (map[int]admission.Material, error) {
	return p.listed.Load().ListedMaterial(ctx, issues, ready, prs)
}

func (f *fixture) admitter(maintainers ...int64) *admission.Admitter {
	return admission.New(f.cache, f.github, heads.New(f.store, f.github), maintainers)
}

type graphVariables struct {
	Number     int
	Expression string
	After      string
	States     []string
}

type graphNode map[string]any

type trackerThreads struct {
	stamp           time.Time
	secondPage      chan struct{}
	releasePage     chan struct{}
	issueReads      atomic.Int64
	includeOutsider atomic.Bool
	editedIssue     atomic.Bool
	removeVouch     atomic.Bool
	failCatchUp     atomic.Bool
	closedPR        atomic.Bool
	large           atomic.Bool
}

func actor(id int) graphNode {
	kind := "User"
	if id == app {
		kind = "Bot"
	}
	return graphNode{"databaseId": id, "__typename": kind, "login": "private-login"}
}

func graphPage(nodes ...graphNode) graphNode {
	return graphNode{"nodes": nodes, "totalCount": len(nodes)}
}

func (s *trackerThreads) issue(number int) graphNode {
	state, title, author := "OPEN", "", maintainer
	switch number {
	case 3:
		title = "tracker issues and search"
	case 4:
		state, title = "CLOSED", "tracker conversation"
	case 5:
		title, author = "tracker unwritten unadmitted", outsider
	case 6:
		title, author = "tracker vouched issue", outsider
	default:
		return nil
	}
	n := graphNode{
		"__typename":       "Issue",
		"number":           number,
		"state":            state,
		"issueState":       state,
		"title":            title,
		"body":             "tracker material",
		"updatedAt":        s.stamp,
		"createdAt":        s.stamp.Add(-time.Hour),
		"author":           actor(author),
		"issueFieldValues": graphPage(),
		"milestone":        graphNode{"title": "private-milestone"},
	}
	if number == 3 && s.editedIssue.Load() {
		n["titleHistory"] = graphPage(graphNode{"actor": actor(outsider), "createdAt": s.stamp})
		n["title"] = "tracker outsider title edit"
	}
	if number == 6 && !s.removeVouch.Load() {
		n["labels"] = graphPage(graphNode{"name": readyLabel})
		n["timelineItems"] = graphPage(graphNode{"actor": actor(maintainer), "createdAt": s.stamp, "label": graphNode{"name": readyLabel}})
	}
	return n
}

func (s *trackerThreads) pr(number int) graphNode {
	state, title := "MERGED", "tracker merged request"
	branch := workitem.Branch(3)
	switch number {
	case 11:
	case 12:
		state, title, branch = "OPEN", "tracker forged published text", workitem.Branch(6)
		if s.closedPR.Load() {
			state = "CLOSED"
		}
	case 13:
		state = "OPEN" // Same branch and text as #11, with a different number.
	default:
		return nil
	}
	return graphNode{
		"__typename":  "PullRequest",
		"number":      number,
		"state":       state,
		"prState":     state,
		"title":       title,
		"body":        "recorded change",
		"author":      actor(app),
		"updatedAt":   s.stamp,
		"headRefName": branch,
		"labels":      graphPage(graphNode{"name": "private-pr-label"}),
	}
}

func (s *trackerThreads) comment(id, author int, body string) graphNode {
	return graphNode{"fullDatabaseId": fmt.Sprint(id), "body": body, "author": actor(author), "createdAt": s.stamp.Add(time.Duration(id) * time.Second)}
}

func (s *trackerThreads) conversation() []graphNode {
	if s.large.Load() {
		var comments []graphNode
		for i := range 12 {
			body := fmt.Sprintf("comment %02d ", i) + strings.Repeat("🐈", 48_000) + " end of comment"
			comments = append(comments, s.comment(i+1, maintainer, body))
		}
		return comments
	}
	edited := s.comment(8, maintainer, "outsider comment edit")
	edited["editor"], edited["lastEditedAt"] = actor(outsider), s.stamp
	return []graphNode{
		s.comment(4, maintainer, "latest admitted note"),
		s.comment(1, maintainer, "earliest admitted note"),
		s.comment(2, maintainer, "second admitted note"),
		s.comment(3, maintainer, "third admitted note"),
		s.comment(5, app, "raw posted plan <!-- seter:plan-marker -->"),
		s.comment(6, app, ""),
		s.comment(7, outsider, "outsider comment body"),
		edited,
	}
}

func (s *trackerThreads) reviews() graphNode {
	review := s.comment(20, maintainer, "trusted review body")
	review["state"] = "APPROVED"
	review["comments"] = graphPage(s.comment(21, maintainer, "trusted review comment"))
	outside := s.comment(22, outsider, "outsider review body")
	outside["state"] = "CHANGES_REQUESTED"
	appReview := s.comment(23, app, "raw App review")
	appReview["comments"] = graphPage(s.comment(24, app, "raw App inline comment"))
	return graphPage(review, outside, appReview)
}

func itemLink(number int, state, repository string) graphNode {
	return graphNode{"number": number, "state": state, "repository": graphNode{"nameWithOwner": repository}}
}

func (s *trackerThreads) graph(f *fakeGitHub, w http.ResponseWriter, req *http.Request, op string, v graphVariables) bool {
	switch op {
	case "Issues":
		s.issueReads.Add(1)
		if !slices.Equal(v.States, []string{"OPEN", "CLOSED"}) {
			f.t.Errorf("Issues states = %v", v.States)
		}
		nodes := []graphNode{s.issue(3), s.issue(4), s.issue(6)}
		if s.includeOutsider.Load() {
			nodes = append(nodes, s.issue(5))
		}
		f.graphReply(w, "issues", graphPage(nodes...))
	case "PRs":
		if !slices.Equal(v.States, []string{"OPEN", "CLOSED", "MERGED"}) {
			f.t.Errorf("PRs states = %v", v.States)
		}
		if s.failCatchUp.Load() {
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		if v.After == "" {
			page := graphPage(s.pr(12))
			page["pageInfo"] = graphNode{"hasNextPage": true, "endCursor": "second"}
			f.graphReply(w, "pullRequests", page)
		} else {
			if v.After != "second" {
				f.t.Errorf("unexpected PR cursor %q", v.After)
			}
			if s.secondPage != nil {
				select {
				case s.secondPage <- struct{}{}:
				default:
				}
				select {
				case <-s.releasePage:
				case <-req.Context().Done():
					return true
				}
			}
			f.graphReply(w, "pullRequests", graphPage(s.pr(11)))
		}
	case "ItemLinks":
		if v.Number >= 11 {
			f.graphReply(w, "issueOrPullRequest", s.pr(v.Number))
			break
		}
		node := s.issue(v.Number)
		if node != nil {
			node["blockedBy"] = graphPage(itemLink(4, "CLOSED", "O/r"), itemLink(234, "OPEN", "private/repo"))
			links := make([]graphNode, 100)
			for i := range links {
				links[i] = itemLink(i+100, "OPEN", "o/r")
			}
			page := graphPage(links...)
			page["totalCount"] = 101
			node["blocking"] = page
		}
		f.graphReply(w, "issueOrPullRequest", node)
	case "Issue":
		f.graphReply(w, "issue", s.issue(v.Number))
	case "PR":
		f.graphReply(w, "pullRequest", s.pr(v.Number))
	case "IssueComments":
		f.graphReply(w, "issue", graphNode{"comments": graphPage(s.conversation()...)})
	case "PRComments":
		f.graphReply(w, "pullRequest", graphNode{"comments": graphPage(s.conversation()...)})
	case "Reviews":
		f.graphReply(w, "pullRequest", graphNode{"reviews": s.reviews()})
	default:
		return false
	}
	return true
}

const trackerConfig = `
[commands]
check = ["test"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[work]
ready_label = "private-ready-label"
`

func (f *fixture) configureTracker(t *testing.T) {
	t.Helper()
	if err := f.store.RecordTarget([]byte(trackerConfig), baseHead); err != nil {
		t.Fatal(err)
	}
	for _, issue := range []int{3, 6} {
		plans := []workitem.Plan{{Generation: 2, Text: "latest plan from the store"}, {Generation: 1, Text: "obsolete plan text"}}
		data, err := json.Marshal(graphNode{"issue": issue, "plans": plans})
		if err != nil {
			t.Fatal(err)
		}
		if written, err := f.store.Write(t.Context(), controlplane.IssueKey(issue), controlplane.Change{Phase: "planned", Cause: "fixture plan", Data: data}); err != nil || !written {
			t.Fatalf("write WorkItem #%d: %t, %v", issue, written, err)
		}
	}
	for i, title := range []string{"tracker merged request", "tracker original published text"} {
		if err := workitem.RecordPullRequestText(t.Context(), f.store, []int{3, 6}[i], 11+i, title, "recorded change"); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *fixture) startTracker(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.reader.Run(ctx, slog.Default())
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func searchRequest(record controlplane.AttemptRecord, query, state string) *apiv1.SearchIssuesRequest {
	return &apiv1.SearchIssuesRequest{AttemptId: record.ID, Generation: record.Generation, Query: query, State: state}
}

func issueRequest(record controlplane.AttemptRecord, number int32, all, reviews bool) *apiv1.ReadIssueRequest {
	return &apiv1.ReadIssueRequest{AttemptId: record.ID, Generation: record.Generation, Number: number, AllComments: all, Reviews: reviews}
}

func (f *fixture) readIssue(t *testing.T, req *apiv1.ReadIssueRequest) *apiv1.ReadIssueResponse {
	t.Helper()
	reply, err := f.api.ReadIssue(as(t.Context(), "holder-token"), req)
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func (f *fixture) search(t *testing.T, req *apiv1.SearchIssuesRequest, wait bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(as(t.Context(), "holder-token"), 5*time.Second)
	defer cancel()
	for {
		reply, err := f.api.SearchIssues(ctx, req)
		if err == nil {
			return reply.GetText()
		}
		if !wait || status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("corpus did not become ready: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func lacksText(t *testing.T, got string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(got, part) {
			t.Errorf("response exposed %q", part)
		}
	}
}

func noPrivateMetadata(t *testing.T, got string) {
	t.Helper()
	lacksText(t, got, "private-login", "private-milestone", readyLabel, "private-pr-label",
		workitem.Branch(3), workitem.Branch(6), "private/repo")
}

// Reject missing or premature corpus notifications on startup and catch-up.
func TestTrackerNotifiesAfterCorpusRefresh(t *testing.T) {
	source := &trackerThreads{stamp: time.Now().UTC().Truncate(time.Second)}
	f := setup(t, &fakeGitHub{threads: source}, maintainer)
	f.configureTracker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	states := make(chan string, 2)
	f.reader = tracker.New(f.github, f.cache, f.policy, f.store, workitem.NewTrackerRecords(f.store), func() {
		_, prs, err := f.reader.Snapshot(ctx)
		if err != nil {
			t.Errorf("snapshot on refresh notification: %v", err)
		}
		states <- prs[12].State
	})
	f.startTracker(t)
	waitForState := func(want string) {
		t.Helper()
		select {
		case got := <-states:
			if got != want {
				t.Fatalf("notified of state %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("no refresh notification for %s: %v", want, ctx.Err())
		}
	}
	waitForState("OPEN")
	source.closedPR.Store(true)
	if _, err := f.reader.SearchIssues(ctx, tracker.SearchRequest{Query: "tracker"}); err != nil {
		t.Fatal(err)
	}
	waitForState("CLOSED")
}

// Reject partial startup results, fallback after a failed catch-up, indexing
// withheld documents, and reusing admission decisions after changes.
func TestSearchIssuesFreshAdmittedCorpus(t *testing.T) {
	source := &trackerThreads{
		stamp:       time.Now().UTC().Truncate(time.Second),
		secondPage:  make(chan struct{}, 1),
		releasePage: make(chan struct{}),
	}
	fake := &fakeGitHub{threads: source}
	f := setup(t, fake, maintainer)
	record := f.grant(t)
	ctx := as(t.Context(), "holder-token")
	req := searchRequest(record, "tracker", "")
	assertUnavailable := func() {
		t.Helper()
		reply, err := f.api.SearchIssues(ctx, req)
		if status.Code(err) != codes.Unavailable || reply != nil {
			t.Fatalf("search = %v, %v; want Unavailable without results", reply, err)
		}
	}
	assertUnavailable() // Target configuration is absent.
	f.configureTracker(t)
	f.startTracker(t)
	select {
	case <-source.secondPage:
	case <-time.After(5 * time.Second):
		t.Fatal("initial full read did not request its second PR page")
	}
	assertUnavailable()
	if issues, prs, err := f.reader.Snapshot(ctx); !errors.Is(err, tracker.ErrNotReady) || issues != nil || prs != nil {
		t.Fatalf("snapshot during full read = %v, %v, %v; want no partial results", issues, prs, err)
	}
	close(source.releasePage)
	baseline := f.search(t, req, true)
	hasText(t, baseline, "#3 issue open", "#4 issue closed", "#6 issue open", "#11 pull merged", "1 withheld items")
	lacksText(t, baseline, "#12", "forged published text")
	// Measures need the complete corpus without another GitHub read or search admission.
	calls := fake.calls.Load()
	issues, prs, err := f.reader.Snapshot(ctx)
	if err != nil || issues[4].State != "CLOSED" || prs[11].State != "MERGED" || prs[12].Number != 12 {
		t.Fatalf("snapshot issues and PRs = %v, %v, %v; want closed issue 4, merged PR 11 and withheld PR 12", issues, prs, err)
	}
	if fake.calls.Load() != calls {
		t.Fatal("snapshot sent another GitHub request")
	}
	closed := f.search(t, searchRequest(record, "tracker", "closed"), false)
	hasText(t, closed, "#4 issue closed", "#11 pull merged")
	lacksText(t, closed, "#3", "#6")
	noPrivateMetadata(t, baseline+closed)

	source.includeOutsider.Store(true)
	withOutsider := f.search(t, req, false)
	lines := func(answer string) string {
		ranked, _, _ := strings.Cut(answer, " withheld items")
		lastLine := strings.LastIndexByte(ranked, '\n')
		return ranked[:lastLine+1]
	}
	if got, want := lines(withOutsider), lines(baseline); got != want {
		t.Errorf("outsider changed ranked lines or scores:\n%s\nwant:\n%s", got, want)
	}
	hasText(t, withOutsider, "2 withheld items")
	lacksText(t, withOutsider, "#5", "unwritten unadmitted")

	source.editedIssue.Store(true) // No timestamp advance, even by one second.
	edited := f.search(t, req, false)
	hasText(t, edited, "3 withheld items")
	lacksText(t, edited, "#3", "outsider title edit")
	withheld := f.readIssue(t, issueRequest(record, 3, true, true)).GetText()
	if withheld != "#3 (issue, open)\nIssue title and body withheld.\n" {
		t.Errorf("withheld issue response = %q", withheld)
	}

	source.removeVouch.Store(true)
	afterLabel := f.search(t, req, false)
	hasText(t, afterLabel, "4 withheld items")
	lacksText(t, afterLabel, "#6", "vouched issue")

	f.policy.listed.Store(f.admitter())
	afterTrust := f.search(t, req, false)
	hasText(t, afterTrust, "5 withheld items", "#11 pull merged")
	lacksText(t, afterTrust, "#4")
	source.failCatchUp.Store(true)
	assertUnavailable()
	source.failCatchUp.Store(false)
	hasText(t, f.search(t, req, false), "#11 pull merged")
}

type searchArrival struct {
	context.Context
	arrived chan struct{}
	once    sync.Once
}

func (c *searchArrival) Done() <-chan struct{} {
	c.once.Do(func() { close(c.arrived) })
	return c.Context.Done()
}

// Reject a catch-up per waiting search, reuse of a catch-up that began before
// a search arrived or failed, and preparation with a stale admission label.
func TestSearchIssuesSharesQueuedCatchUp(t *testing.T) {
	const waiters = 3
	for _, tt := range []struct {
		name string
		fail bool
	}{
		{name: "shared catch-up"},
		{name: "failed catch-up is not shared", fail: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := &trackerThreads{
				stamp:       time.Now().UTC().Truncate(time.Second),
				secondPage:  make(chan struct{}, 1),
				releasePage: make(chan struct{}),
			}
			f := setup(t, &fakeGitHub{threads: source}, maintainer)
			f.configureTracker(t)
			f.startTracker(t)

			var searches sync.WaitGroup
			defer searches.Wait()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			waitFor := func(ch <-chan struct{}, event string) {
				t.Helper()
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatalf("waiting for %s: %v", event, ctx.Err())
				}
			}
			waitFor(source.secondPage, "full pass's second PR page")
			select {
			case source.releasePage <- struct{}{}:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			type result struct {
				text string
				err  error
			}
			req := tracker.SearchRequest{Query: "tracker"}
			first := make(chan result, 1)
			searches.Go(func() {
				for {
					answer, err := f.reader.SearchIssues(ctx, req)
					if !errors.Is(err, tracker.ErrNotReady) {
						first <- result{answer, err}
						return
					}
					select {
					case <-ctx.Done():
						first <- result{err: ctx.Err()}
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
			})
			waitFor(source.secondPage, "first search's second PR page")
			reads := source.issueReads.Load()
			if tt.fail {
				source.failCatchUp.Store(true)
			} else {
				source.editedIssue.Store(true)
				cfg := strings.Replace(trackerConfig, readyLabel, "new-ready-label", 1)
				if err := f.store.RecordTarget([]byte(cfg), briefHead); err != nil {
					t.Fatal(err)
				}
			}
			results := make(chan result, waiters)
			for range waiters {
				arrival := &searchArrival{Context: ctx, arrived: make(chan struct{})}
				searches.Go(func() {
					answer, err := f.reader.SearchIssues(arrival, req)
					results <- result{answer, err}
				})
				waitFor(arrival.arrived, "search arrival")
			}
			close(source.releasePage)
			searches.Wait()
			got := <-first
			if got.err != nil {
				t.Fatalf("first search: %v", got.err)
			}
			hasText(t, got.text, "#3 issue open")
			if !tt.fail {
				lacksText(t, got.text, "#6")
			}

			for range waiters {
				got := <-results
				if tt.fail {
					var refused *github.StatusError
					if !errors.As(got.err, &refused) || refused.Status != http.StatusBadRequest {
						t.Errorf("waiting search = %q, %v; want GitHub HTTP 400", got.text, got.err)
					}
				} else if got.err != nil {
					t.Errorf("waiting search: %v", got.err)
				} else {
					hasText(t, got.text, "#11 pull merged")
					lacksText(t, got.text, "#3", "#6")
				}
			}
			wantReads := int64(1)
			if tt.fail {
				wantReads = waiters
			}
			if got := source.issueReads.Load() - reads; got != wantReads {
				t.Errorf("waiting searches made %d Issues reads, want %d", got, wantReads)
			}
		})
	}
}

// Reject leaking raw App text, returning unadmitted material or metadata,
// and requiring the search index for a direct read.
func TestReadIssueAdmittedThread(t *testing.T) {
	source := &trackerThreads{stamp: time.Now().UTC().Truncate(time.Second)}
	f := setup(t, &fakeGitHub{threads: source}, maintainer)
	record := f.grant(t)
	ctx := as(t.Context(), "holder-token")
	if reply, err := f.api.ReadIssue(ctx, issueRequest(record, 3, false, false)); status.Code(err) != codes.Unavailable || reply != nil {
		t.Fatalf("read without target = %v, %v", reply, err)
	}
	f.configureTracker(t)
	latest := f.readIssue(t, issueRequest(record, 3, false, false)).GetText()
	hasText(t, latest, "#3 (issue, open)", "tracker issues and search", "blocked by: #4 (closed)",
		"1 in other repositories", "blocks: #100 (open)", "1 beyond the first 100",
		"Plan (generation 2)", "latest plan from the store", "latest admitted note", "omitted: 1 earlier comments of 4",
		"2 texts withheld. 1 App texts left out.", source.stamp.Add(4*time.Second).Format(time.RFC3339))
	lacksText(t, latest, "earliest admitted note", "obsolete plan text", "raw posted plan", "seter:plan-marker",
		"outsider comment body", "outsider comment edit", "#234")
	earlier := f.readIssue(t, issueRequest(record, 3, true, false)).GetText()
	hasText(t, earlier, "earliest admitted note", "latest admitted note")
	if strings.Index(earlier, "earliest admitted note") > strings.Index(earlier, "latest admitted note") {
		t.Error("comments were displayed out of time order")
	}

	pr := f.readIssue(t, issueRequest(record, 11, false, false)).GetText()
	hasText(t, pr, "#11 (pull, merged)", "tracker merged request", "WorkItem issue #3",
		"omitted: 1 reviews and 1 review comments", "3 texts withheld. 3 App texts left out.")
	lacksText(t, pr, "trusted review body", "trusted review comment", "latest plan from the store")

	reviewed := f.readIssue(t, issueRequest(record, 11, false, true)).GetText()
	hasText(t, reviewed, "review, approved", "trusted review body", "review comment,", "trusted review comment")
	lacksText(t, reviewed, "outsider review body", "raw App review", "raw App inline comment")

	mismatch := f.readIssue(t, issueRequest(record, 12, false, true)).GetText()
	hasText(t, mismatch, "Pull request title and body withheld", "latest admitted note", "trusted review body",
		"4 texts withheld. 3 App texts left out.")
	lacksText(t, mismatch, "forged published text", "recorded change", "original published text")
	impostor := f.readIssue(t, issueRequest(record, 13, false, false)).GetText()
	hasText(t, impostor, "Pull request title and body withheld")
	lacksText(t, impostor, "WorkItem issue", "tracker merged request", "recorded change")
	noPrivateMetadata(t, latest+earlier+pr+reviewed+mismatch+impostor)
	outsider := f.readIssue(t, issueRequest(record, 5, true, true)).GetText()
	if outsider != "#5 (issue, open)\nIssue title and body withheld.\n" {
		t.Errorf("outsider issue response = %q", outsider)
	}
}

// Reject slicing through four-byte runes, starving newer comments in favor of
// older ones, and silently leaving review text out of an oversized thread.
func TestReadIssueOutputLimit(t *testing.T) {
	source := &trackerThreads{stamp: time.Now().UTC().Truncate(time.Second)}
	source.large.Store(true)
	f := setup(t, &fakeGitHub{threads: source}, maintainer)
	f.configureTracker(t)
	record := f.grant(t)
	latest := f.readIssue(t, issueRequest(record, 11, false, true)).GetText()
	hasText(t, latest, "comment 11 🐈", "Newest comment cut to the latest-comments limit", "trusted review body")
	lacksText(t, latest, "comment 10", "end of comment")
	reply := f.readIssue(t, issueRequest(record, 11, true, true))
	got := reply.GetText()
	hasText(t, got, "Conversation cut to the output limit", "Reviews cut to the output limit",
		"Try reviews=true without all_comments", "comment 11 🐈")
	lacksText(t, got, "comment 00")
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) > 240_000 || proto.Size(reply) > apitransport.MaxMessageSize {
		t.Errorf("invalid or oversized response (%d bytes)", proto.Size(reply))
	}
}

func TestTrackerValidatesSearchAndIssue(t *testing.T) {
	fake := &fakeGitHub{threads: &trackerThreads{}}
	f := setup(t, fake)
	f.configureTracker(t)
	record := f.grant(t)
	ctx := as(t.Context(), "holder-token")
	for _, req := range []*apiv1.SearchIssuesRequest{
		searchRequest(record, " ", "all"),
		searchRequest(record, "tracker", "merged"),
	} {
		if _, err := f.api.SearchIssues(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("invalid search = %v", err)
		}
	}
	if _, err := f.api.ReadIssue(ctx, issueRequest(record, 0, false, false)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("invalid item read = %v", err)
	}
	if fake.calls.Load() != 0 {
		t.Error("invalid request reached GitHub")
	}
	if _, err := f.api.ReadIssue(ctx, issueRequest(record, 10, false, false)); status.Code(err) != codes.NotFound {
		t.Errorf("missing item read = %v", err)
	}
}
