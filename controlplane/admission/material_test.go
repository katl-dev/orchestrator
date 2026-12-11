package admission

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	_ "modernc.org/sqlite"
)

// The App's bot account, as GitHub's user lookup returns it. GitHub records
// what the App posts under this ID.
const botID = 99

type fakeGitHub struct {
	mu       sync.Mutex
	issue    map[string]any
	pr       map[string]any
	comments []any // Issue conversation, as GraphQL comment nodes.
	prNotes  []any
	reviews  []any
	activity []map[string]any
	appFails bool
	queries  []string
}

func (f *fakeGitHub) queried(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, q := range f.queries {
		if strings.HasPrefix(q, prefix) {
			n++
		}
	}
	return n
}

func actor(typename string, id int64) map[string]any {
	return map[string]any{"__typename": typename, "databaseId": id}
}

func person(id int64) map[string]any { return actor("User", id) }
func bot() map[string]any            { return actor("Bot", botID) }

func at(d time.Duration) time.Time { return base.Add(d) }

// issueNode is an issue by author, created at base. Edits and labels are added
// by the caller.
func issueNode(author map[string]any) map[string]any {
	return map[string]any{
		"number": 7, "state": "OPEN", "title": "Admit text", "body": "Do it", "createdAt": base, "updatedAt": base,
		"author": author,
	}
}

func commentNode(id int64, body string, author map[string]any, editor map[string]any, edited time.Duration) map[string]any {
	node := map[string]any{"databaseId": id, "body": body, "createdAt": base, "author": author}
	if editor != nil {
		node["editor"], node["lastEditedAt"] = editor, at(edited)
	}
	return node
}

func labelEvents(id int64, label string, when time.Duration) (map[string]any, []any) {
	labels := map[string]any{"nodes": []any{map[string]any{"name": label}}}
	return labels, []any{map[string]any{"label": map[string]string{"name": label}, "actor": person(id), "createdAt": at(when)}}
}

func (f *fakeGitHub) connection(nodes []any, start, size int) map[string]any {
	stop := min(start+size, len(nodes))
	return map[string]any{
		"nodes":    nodes[start:stop],
		"pageInfo": map[string]any{"hasNextPage": stop < len(nodes), "endCursor": string(rune('a' + stop))},
	}
}

func cursorStart(after *string) int {
	if after == nil {
		return 0
	}
	return int([]rune(*after)[0] - 'a')
}

type env struct {
	*fakeGitHub
	client *github.Client
	store  *controlplane.Store
}

func setup(t *testing.T) *env {
	t.Helper()
	f := &fakeGitHub{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		switch r.URL.Path {
		case "/repos/o/r/installation":
			write(map[string]int{"id": 123})
		case "/app/installations/123/access_tokens":
			write(map[string]any{"token": "token", "expires_at": time.Now().Add(time.Hour)})
		case "/app":
			f.mu.Lock()
			f.queries = append(f.queries, "GET /app")
			fails := f.appFails
			f.mu.Unlock()
			if fails {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			write(map[string]any{"slug": "seter", "id": 42})
		case "/users/seter[bot]":
			write(map[string]any{"id": botID})
		case "/repos/o/r/activity":
			f.mu.Lock()
			defer f.mu.Unlock()
			write(f.activity)
		case "/graphql":
			var req struct {
				Query     string
				Variables struct{ After *string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode GraphQL request: %v", err)
				return
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.queries = append(f.queries, req.Query)
			start := cursorStart(req.Variables.After)
			reply := func(field string, value any) {
				write(map[string]any{"data": map[string]any{"repository": map[string]any{field: value}}})
			}
			switch {
			case strings.HasPrefix(req.Query, "query Issue("):
				reply("issue", f.issue)
			case strings.HasPrefix(req.Query, "query PR("):
				reply("pullRequest", f.pr)
			case strings.HasPrefix(req.Query, "query IssueComments("):
				reply("issue", map[string]any{"comments": f.connection(f.comments, start, 2)})
			case strings.HasPrefix(req.Query, "query PRComments("):
				reply("pullRequest", map[string]any{"comments": f.connection(f.prNotes, start, 2)})
			case strings.HasPrefix(req.Query, "query Reviews("):
				reply("pullRequest", map[string]any{"reviews": f.connection(f.reviews, start, 2)})
			default:
				t.Errorf("unexpected GraphQL query %.30s", req.Query)
			}
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	client, err := github.NewClient(server.URL, "o/r", "42",
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "orchestrator.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &env{fakeGitHub: f, client: client, store: store}
}

// admitter builds an Admitter over a new cache, so each call reads GitHub as
// the test left it.
func (e *env) admitter(maintainers ...int64) *Admitter {
	return New(github.NewCache(e.client, nil), e.client, heads.New(e.store, e.client), maintainers)
}

func ids(comments []Comment) []int64 {
	var got []int64
	for _, c := range comments {
		got = append(got, c.ID)
	}
	return got
}

func TestIssueMaterialAppliesTheCommentRow(t *testing.T) {
	e := setup(t)
	e.issue = issueNode(person(maintainer))
	e.comments = []any{
		commentNode(1, "trusted", person(maintainer), nil, 0),
		commentNode(2, "trusted, edited by an outsider", person(maintainer), person(outsider), time.Minute),
		commentNode(3, "outsider", person(outsider), nil, 0),
		commentNode(4, "outsider, edited by the maintainer", person(outsider), person(maintainer), time.Minute),
		commentNode(5, "the App's marker comment", bot(), nil, 0),
		commentNode(6, "trusted, edited by the maintainer", person(maintainer), person(maintainer), time.Minute),
		commentNode(7, "deleted author", nil, nil, 0),
	}
	m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Admitted || m.Title.String() != "Admit text" || m.Body.String() != "Do it" {
		t.Fatalf("material = %+v", m)
	}
	// The App's comment is absent and uncounted, the three outsiders' are counted.
	if got := ids(m.Comments); !slices.Equal(got, []int64{1, 6}) || m.Withheld != 4 {
		t.Errorf("comments %v, withheld %d; want [1 6] and 4", got, m.Withheld)
	}
	for _, c := range m.Comments {
		if strings.Contains(c.Body.String(), "edited by an outsider") {
			t.Errorf("withheld text reached the material: %q", c.Body)
		}
	}
}

func TestIssueMaterialOfAnIssueNotAdmittedHoldsNothing(t *testing.T) {
	e := setup(t)
	e.issue = issueNode(person(outsider))
	e.comments = []any{commentNode(1, "trusted", person(maintainer), nil, 0)}
	m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err != nil {
		t.Fatal(err)
	}
	if m.Admitted || m.Title.String() != "" || m.Body.String() != "" || len(m.Comments) != 0 {
		t.Errorf("material of an unvouched issue = %+v", m)
	}
	if n := e.queried("query IssueComments("); n != 0 {
		t.Errorf("read the comments of an issue that is not admitted: %d queries", n)
	}
}

func TestIssueMaterialFollowsTheMaintainerList(t *testing.T) {
	e := setup(t)
	e.issue = issueNode(person(maintainer))
	for _, test := range []struct {
		maintainers []int64
		want        bool
	}{{[]int64{maintainer}, true}, {nil, false}, {[]int64{outsider}, false}, {[]int64{maintainer}, true}} {
		m, err := e.admitter(test.maintainers...).IssueMaterial(t.Context(), 7, ready)
		if err != nil || m.Admitted != test.want {
			t.Errorf("list %v: admitted %t, error %v; want %t", test.maintainers, m.Admitted, err, test.want)
		}
	}
}

// A vouched issue is read from GitHub each time, so an outsider's edit is seen.
func TestIssueMaterialLabelVouchesOnlyUntilAnOutsiderEdits(t *testing.T) {
	e := setup(t)
	e.issue = issueNode(person(outsider))
	e.issue["labels"], e.issue["timelineItems"] = func() (any, any) {
		labels, events := labelEvents(maintainer, ready, time.Minute)
		return labels, map[string]any{"nodes": events, "totalCount": 1}
	}()
	admitted := func() bool {
		t.Helper()
		m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
		if err != nil {
			t.Fatal(err)
		}
		return m.Admitted
	}
	if !admitted() {
		t.Fatal("maintainer's label did not vouch")
	}
	e.issue["editor"], e.issue["lastEditedAt"] = person(outsider), at(2*time.Minute)
	if admitted() {
		t.Fatal("an outsider's edit after the label did not withdraw admission")
	}
	_, events := labelEvents(maintainer, ready, 3*time.Minute)
	e.issue["timelineItems"] = map[string]any{"nodes": events, "totalCount": 1}
	e.issue["labels"] = map[string]any{"nodes": []any{map[string]any{"name": ready}}}
	if !admitted() {
		t.Fatal("label applied again did not vouch")
	}
	// The App's label never vouches, even when the list names the App.
	app := actor("Bot", botID)
	e.issue["timelineItems"] = map[string]any{"nodes": []any{map[string]any{
		"label": map[string]string{"name": ready}, "actor": app, "createdAt": at(4 * time.Minute),
	}}, "totalCount": 1}
	m, err := e.admitter(maintainer, botID).IssueMaterial(t.Context(), 7, ready)
	if err != nil || m.Admitted {
		t.Fatalf("a label applied by the App vouched: %+v, %v", m, err)
	}
}

func TestIssueMaterialReadsEveryPageOfComments(t *testing.T) {
	e := setup(t)
	e.issue = issueNode(person(maintainer))
	for i := int64(1); i <= 5; i++ {
		e.comments = append(e.comments, commentNode(i, "text", person(maintainer), nil, 0))
	}
	m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err != nil || len(m.Comments) != 5 {
		t.Fatalf("comments = %v, error %v; want 5", ids(m.Comments), err)
	}
}

func TestMaterialIsNeverPartialWhenGitHubFails(t *testing.T) {
	e := setup(t)
	e.issue = issueNode(person(maintainer))
	e.comments = []any{commentNode(1, "text", person(maintainer), nil, 0)}

	e.appFails = true
	m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err == nil || m.Admitted || len(m.Comments) != 0 {
		t.Fatalf("with the App's account unknown: %+v, %v; want an error and nothing", m, err)
	}
	// Only a success is kept: the next call asks again and admits.
	e.mu.Lock()
	e.appFails = false
	e.mu.Unlock()
	if m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready); err != nil || !m.Admitted {
		t.Fatalf("after the lookup recovers: %+v, %v", m, err)
	}

	// A comment page that cannot be read is an error, not the comments read so far.
	e.mu.Lock()
	e.comments = []any{"not a comment"}
	e.mu.Unlock()
	m, err = e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err == nil || m.Admitted || len(m.Comments) != 0 {
		t.Fatalf("with unreadable comments: %+v, %v; want an error and nothing", m, err)
	}
}

func prNode(author map[string]any, title, body string) map[string]any {
	return map[string]any{"number": 9, "state": "OPEN", "title": title, "body": body, "author": author}
}

func TestPRMaterial(t *testing.T) {
	e := setup(t)
	e.pr = prNode(bot(), "Add admission", "Closes #67")
	e.prNotes = []any{
		commentNode(1, "maintainer asks for a change", person(maintainer), nil, 0),
		commentNode(2, "outsider", person(outsider), nil, 0),
		commentNode(3, "the App's status", bot(), nil, 0),
	}
	nested := func(total int, nodes ...any) map[string]any {
		return map[string]any{"totalCount": total, "nodes": nodes}
	}
	review := func(node map[string]any, comments map[string]any) map[string]any {
		node["comments"] = comments
		return node
	}
	e.reviews = []any{
		review(commentNode(10, "approved", person(maintainer), nil, 0), nested(2,
			commentNode(11, "inline", person(maintainer), nil, 0),
			commentNode(12, "inline, edited by an outsider", person(maintainer), person(outsider), time.Minute))),
		review(commentNode(13, "", person(outsider), nil, 0), nested(0)),
		// The page holds one of three review comments.
		review(commentNode(14, "outsider's review", person(outsider), nil, 0), nested(3,
			commentNode(15, "inline", person(maintainer), nil, 0))),
	}
	m, err := e.admitter(maintainer).PRMaterial(t.Context(), 9, "Add admission", "Closes #67")
	if err != nil {
		t.Fatal(err)
	}
	if !m.Admitted || m.Title.String() != "Add admission" || m.Body.String() != "Closes #67" {
		t.Fatalf("material = %+v", m)
	}
	// Withheld: the outsider's note, the edited inline comment, the outsider's
	// review and the two review comments the page did not hold.
	if got := ids(m.Comments); !slices.Equal(got, []int64{1, 10, 11, 15}) || m.Withheld != 5 {
		t.Errorf("comments %v, withheld %d; want [1 10 11 15] and 5", got, m.Withheld)
	}

	// Text that differs by one byte from the control plane's record is withheld,
	// and what people said about the pull request is still read.
	m, err = e.admitter(maintainer).PRMaterial(t.Context(), 9, "Add admission", "Closes #67 ")
	if err != nil || m.Admitted || m.Title.String() != "" || m.Body.String() != "" || len(m.Comments) != 4 {
		t.Errorf("edited text: %+v, %v", m, err)
	}

	// A pull request the App did not open is not admitted, whoever did.
	e.pr = prNode(person(maintainer), "Add admission", "Closes #67")
	m, err = e.admitter(maintainer).PRMaterial(t.Context(), 9, "Add admission", "Closes #67")
	if err != nil || m.Admitted || m.Title.String() != "" || m.Body.String() != "" {
		t.Errorf("pull request opened by the maintainer: %+v, %v", m, err)
	}
}

func activityEntry(id int64, typ, after string, actorID int64) map[string]any {
	return map[string]any{
		"id": id, "ref": "refs/heads/work/7", "after": after, "activity_type": typ, "actor": map[string]any{"id": actorID},
	}
}

func TestHeadAdmittedByATrustedMoveOfTheCommit(t *testing.T) {
	item := controlplane.IssueKey(7)
	// Two actors moved the same ref to the same commit, one of them trusted.
	both := []map[string]any{activityEntry(2, "force_push", "A", outsider), activityEntry(1, "push", "A", maintainer)}
	onlyOutsider := []map[string]any{activityEntry(2, "force_push", "A", outsider)}
	for _, test := range []struct {
		name        string
		activity    []map[string]any
		maintainers []int64
		want        bool
	}{
		{"trusted and untrusted move the commit", both, []int64{maintainer}, true},
		{"only the untrusted actor moved it", onlyOutsider, []int64{maintainer}, false},
		{"the trusted actor left the list", both, []int64{outsider + 1}, false},
		{"the App moved it", []map[string]any{activityEntry(1, "push", "A", botID)}, nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := setup(t)
			e.activity = test.activity
			got, err := e.admitter(test.maintainers...).HeadAdmitted(t.Context(), item, "work/7", "A")
			if err != nil || got != test.want {
				t.Errorf("HeadAdmitted = %t, %v; want %t", got, err, test.want)
			}
		})
	}
}

func TestRecordWithheldCountsInTheEventLog(t *testing.T) {
	e := setup(t)
	key := controlplane.IssueKey(7)
	if _, err := e.store.Write(t.Context(), key, controlplane.Change{Phase: "waiting", Cause: "created"}); err != nil {
		t.Fatal(err)
	}
	events := func() []string {
		t.Helper()
		all, err := e.store.Events(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		var causes []string
		for _, event := range all {
			causes = append(causes, event.Cause)
		}
		return causes
	}
	if err := RecordWithheld(t.Context(), e.store, key, Material{Admitted: true}); err != nil {
		t.Fatal(err)
	}
	if got := events(); !slices.Equal(got, []string{"created"}) {
		t.Fatalf("a brief that withheld nothing recorded %v", got)
	}
	if err := RecordWithheld(t.Context(), e.store, key, Material{Admitted: true, Withheld: 3}); err != nil {
		t.Fatal(err)
	}
	if got := events(); !slices.Equal(got, []string{"created", "withheld 3 texts from the brief"}) {
		t.Fatalf("events = %v", got)
	}
}
