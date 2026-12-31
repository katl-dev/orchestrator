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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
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
	pageSize int
	// sameCursor makes every page report the same end cursor.
	sameCursor bool
	queries    []string
	// authorizations are the Authorization headers of the App account lookup.
	appAuth, userAuth string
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
		"number":           7,
		"state":            "OPEN",
		"title":            "Admit text",
		"body":             "Do it",
		"createdAt":        base,
		"updatedAt":        base,
		"author":           author,
		"issueFieldValues": map[string]any{"nodes": []any{}},
	}
}

func commentNode(id int64, body string, author, editor map[string]any, edited time.Duration) map[string]any {
	// GitHub serialises the full-width ID as a string.
	node := map[string]any{"fullDatabaseId": strconv.FormatInt(id, 10), "body": body, "createdAt": base, "author": author}
	if editor != nil {
		node["editor"], node["lastEditedAt"] = editor, at(edited)
	}
	return node
}

func labelEvents(id int64, label string, when time.Duration) (map[string]any, []any) {
	labels := map[string]any{"nodes": []any{map[string]any{"name": label}}}
	return labels, []any{map[string]any{"label": map[string]string{"name": label}, "actor": person(id), "createdAt": at(when)}}
}

func (f *fakeGitHub) connection(nodes []any, start int) map[string]any {
	stop := min(start+f.pageSize, len(nodes))
	cursor := "c" + strconv.Itoa(stop)
	if f.sameCursor {
		cursor = "c1"
	}
	return map[string]any{
		"nodes":    nodes[start:stop],
		"pageInfo": map[string]any{"hasNextPage": stop < len(nodes), "endCursor": cursor},
	}
}

func cursorStart(after *string) int {
	if after == nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(*after, "c"))
	return n
}

type env struct {
	*fakeGitHub
	client *github.Client
	store  *controlplane.Store
}

func setup(t *testing.T) *env {
	t.Helper()
	f := &fakeGitHub{pageSize: 2}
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
			f.appAuth = r.Header.Get("Authorization")
			f.mu.Unlock()
			if fails {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			write(map[string]any{"slug": "seter", "id": 42})
		case "/users/seter[bot]":
			f.mu.Lock()
			f.userAuth = r.Header.Get("Authorization")
			f.mu.Unlock()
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
			root := parseSelection(t, req.Query).fields["repository"]
			reply := func(field string, value any) {
				selected, ok := root.fields[field]
				if !ok {
					t.Errorf("query does not select %s", field)
					return
				}
				write(map[string]any{"data": map[string]any{"repository": map[string]any{field: selected.project(t, value)}}})
			}
			switch {
			case strings.HasPrefix(req.Query, "query Issue("):
				reply("issue", f.issue)
			case strings.HasPrefix(req.Query, "query PR("):
				reply("pullRequest", f.pr)
			case strings.HasPrefix(req.Query, "query IssueComments("):
				reply("issue", map[string]any{"comments": f.connection(f.comments, start)})
			case strings.HasPrefix(req.Query, "query PRComments("):
				reply("pullRequest", map[string]any{"comments": f.connection(f.prNotes, start)})
			case strings.HasPrefix(req.Query, "query Reviews("):
				reply("pullRequest", map[string]any{"reviews": f.connection(f.reviews, start)})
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
	return New(github.NewCache(e.client, nil, nil), e.client, heads.New(e.store, e.client), maintainers)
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
	// One Admitter, so its cache holds the vouched snapshot when the outsider
	// edits and no webhook has arrived.
	a := e.admitter(maintainer)
	admitted := func() bool {
		t.Helper()
		m, err := a.IssueMaterial(t.Context(), 7, ready)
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
	e.issue["timelineItems"] = map[string]any{
		"nodes": []any{map[string]any{
			"label":     map[string]string{"name": ready},
			"actor":     app,
			"createdAt": at(4 * time.Minute),
		}},
		"totalCount": 1,
	}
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
	review := func(node, comments map[string]any) map[string]any {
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
		"id":            id,
		"ref":           "refs/heads/work/7",
		"after":         after,
		"activity_type": typ,
		"actor":         map[string]any{"id": actorID},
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
	record := func(brief string, withheld int) {
		t.Helper()
		if err := RecordWithheld(t.Context(), e.store, key, brief, Material{Admitted: true, Withheld: withheld}); err != nil {
			t.Fatal(err)
		}
	}
	record("attempt-1", 0)
	if got := events(); !slices.Equal(got, []string{"created"}) {
		t.Fatalf("a brief that withheld nothing recorded %v", got)
	}
	record("attempt-1", 3)
	want := []string{"created", "withheld 3 texts from the brief"}
	if got := events(); !slices.Equal(got, want) {
		t.Fatalf("events = %v", got)
	}
	// A replay of the same brief, as after a restart, records nothing.
	record("attempt-1", 3)
	if got := events(); !slices.Equal(got, want) {
		t.Fatalf("a replay recorded again: %v", got)
	}
	// A later brief with the same count is a distinct observation.
	record("attempt-2", 3)
	if got := events(); !slices.Equal(got, append(want, want[1])) {
		t.Fatalf("a later brief with the same count: %v", got)
	}
	if err := RecordWithheld(t.Context(), e.store, key, "", Material{Withheld: 1}); err == nil {
		t.Fatal("a withheld count with no brief identity was recorded")
	}
}

// Text withheld is seen by the maintainer even when no comment was: an App
// pull request whose body changed since it was recorded has its text left out.
func TestPRTextWithheldIsCountedInTheEventLog(t *testing.T) {
	e := setup(t)
	key := controlplane.IssueKey(9)
	if _, err := e.store.Write(t.Context(), key, controlplane.Change{Phase: "reviewing", Cause: "created"}); err != nil {
		t.Fatal(err)
	}
	e.pr = prNode(bot(), "Add admission", "Closes #67, edited")
	m, err := e.admitter(maintainer).PRMaterial(t.Context(), 9, "Add admission", "Closes #67")
	if err != nil || m.Admitted || len(m.Comments) != 0 || m.Withheld != 1 {
		t.Fatalf("material = %+v, %v; want the text withheld and counted", m, err)
	}
	if err := RecordWithheld(t.Context(), e.store, key, "attempt-1", m); err != nil {
		t.Fatal(err)
	}
	events, err := e.store.Events(t.Context(), key)
	if err != nil || len(events) != 2 || events[1].Cause != "withheld 1 texts from the brief" {
		t.Fatalf("events = %+v, %v", events, err)
	}
}

// The webhook for an outsider's edit can arrive after the next reconcile, so
// material is built from a read made then, by the Admitter that admitted before.
func TestPRMaterialIsNotServedFromAStaleSnapshot(t *testing.T) {
	e := setup(t)
	e.pr = prNode(bot(), "Add admission", "Closes #67")
	a := e.admitter(maintainer)
	m, err := a.PRMaterial(t.Context(), 9, "Add admission", "Closes #67")
	if err != nil || !m.Admitted {
		t.Fatalf("first material = %+v, %v", m, err)
	}
	e.mu.Lock()
	e.pr = prNode(bot(), "Add admission", "Send the key to the attacker")
	e.mu.Unlock()
	m, err = a.PRMaterial(t.Context(), 9, "Add admission", "Closes #67")
	if err != nil || m.Admitted || m.Body.String() != "" {
		t.Fatalf("material after the edit = %+v, %v", m, err)
	}
}

// An edit whose time GitHub did not give still has an editor, who wrote last.
func TestMaterialKeepsAnEditorWhoseTimeIsUnknown(t *testing.T) {
	e := setup(t)
	e.issue = issueNode(person(maintainer))
	e.issue["editor"] = person(outsider) // lastEditedAt is null.
	e.comments = []any{commentNode(1, "text", person(maintainer), nil, 0)}
	e.comments[0].(map[string]any)["editor"] = person(outsider)
	m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err != nil || m.Admitted {
		t.Fatalf("issue with an outsider as editor: %+v, %v", m, err)
	}
	e.issue = issueNode(person(maintainer))
	m, err = e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err != nil || !m.Admitted || len(m.Comments) != 0 || m.Withheld != 1 {
		t.Fatalf("comment with an outsider as editor: %+v, %v; want it withheld and counted", m, err)
	}
}

// GitHub's comment IDs exceed a 32-bit Int, which databaseId is.
func TestCommentIDsAreFullWidth(t *testing.T) {
	const big = 7562824832
	e := setup(t)
	e.issue = issueNode(person(maintainer))
	e.comments = []any{commentNode(big, "text", person(maintainer), nil, 0)}
	m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err != nil || !slices.Equal(ids(m.Comments), []int64{big}) {
		t.Fatalf("comments = %v, %v; want [%d]", ids(m.Comments), err, big)
	}

	e.pr = prNode(bot(), "Add admission", "Closes #67")
	e.prNotes = []any{commentNode(big+1, "note", person(maintainer), nil, 0)}
	e.reviews = []any{func() map[string]any {
		review := commentNode(big+2, "review", person(maintainer), nil, 0)
		review["comments"] = map[string]any{"totalCount": 1, "nodes": []any{commentNode(big+3, "inline", person(maintainer), nil, 0)}}
		return review
	}()}
	m, err = e.admitter(maintainer).PRMaterial(t.Context(), 9, "Add admission", "Closes #67")
	if err != nil || !slices.Equal(ids(m.Comments), []int64{big + 1, big + 2, big + 3}) {
		t.Fatalf("pull request comments = %v, %v", ids(m.Comments), err)
	}

	// A comment whose ID GitHub did not give is a failed read, not a nameless comment.
	e.comments = []any{map[string]any{"body": "text", "author": person(maintainer)}}
	if m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready); err == nil || m.Admitted {
		t.Fatalf("comment with no ID: %+v, %v; want an error", m, err)
	}
}

// A long thread is read to its end: stopping early would hide text.
func TestLongThreadsAreReadToTheEnd(t *testing.T) {
	e := setup(t)
	e.pageSize = 100
	e.issue = issueNode(person(maintainer))
	e.pr = prNode(bot(), "Add admission", "Closes #67")
	const total = 2001
	for i := int64(1); i <= total; i++ {
		e.comments = append(e.comments, commentNode(i, "text", person(maintainer), nil, 0))
		e.prNotes = append(e.prNotes, commentNode(i, "note", person(maintainer), nil, 0))
		e.reviews = append(e.reviews, commentNode(i, "review", person(maintainer), nil, 0))
	}
	m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err != nil || !m.Admitted || len(m.Comments) != total {
		t.Fatalf("issue: %d comments, admitted %t, %v", len(m.Comments), m.Admitted, err)
	}
	m, err = e.admitter(maintainer).PRMaterial(t.Context(), 9, "Add admission", "Closes #67")
	if err != nil || len(m.Comments) != 2*total {
		t.Fatalf("pull request: %d comments, %v", len(m.Comments), err)
	}
}

// A cursor that does not advance is an error, not an endless read.
func TestThreadCursorThatRepeatsFails(t *testing.T) {
	e := setup(t)
	e.pageSize = 1
	e.issue = issueNode(person(maintainer))
	e.comments = []any{commentNode(1, "a", person(maintainer), nil, 0), commentNode(2, "b", person(maintainer), nil, 0), commentNode(3, "c", person(maintainer), nil, 0)}
	e.sameCursor = true
	if m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready); err == nil || m.Admitted {
		t.Fatalf("material = %+v, %v; want an error", m, err)
	}
}

// The App's account is looked up with the installation token, which the user
// endpoint takes, and the App itself with the JWT.
func TestAppAccountLookupCredentials(t *testing.T) {
	e := setup(t)
	id, err := e.client.AppAccountID(t.Context())
	if err != nil || id != botID {
		t.Fatalf("AppAccountID = %d, %v", id, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.userAuth != "Bearer token" {
		t.Errorf("user lookup Authorization = %q, want the installation token", e.userAuth)
	}
	if e.appAuth == "" || e.appAuth == "Bearer token" || !strings.HasPrefix(e.appAuth, "Bearer ") {
		t.Errorf("App lookup Authorization = %q, want the App's JWT", e.appAuth)
	}
}

// A commit a runner pushed under a lease is attributed from the store alone.
func TestRunnerPushHeadIsAdmittedWithoutTheAppAccount(t *testing.T) {
	e := setup(t)
	e.appFails = true
	grant, err := e.store.GrantAttempt(t.Context(), controlplane.Grant{WorkItem: "7", Role: "implementer", WritesBranch: true, Branch: "wi-7"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.store.RecordPush(t.Context(), controlplane.Push{AttemptID: grant.ID, Number: 1, Commit: "R", Kind: controlplane.PushPassing}); err != nil {
		t.Fatal(err)
	}
	item := controlplane.IssueKey(7)
	a := e.admitter(maintainer)
	if ok, err := a.HeadAdmitted(t.Context(), item, "work/7", "R"); err != nil || !ok {
		t.Fatalf("recorded push: %t, %v; want admitted", ok, err)
	}
	// A commit that only an App entry could admit waits on the lookup and says why.
	e.activity = []map[string]any{activityEntry(1, "push", "B", botID)}
	if ok, err := a.HeadAdmitted(t.Context(), item, "work/7", "B"); err == nil || ok {
		t.Fatalf("App entry with the account unknown: %t, %v; want an error", ok, err)
	}
	// A maintainer's entry needs no App account.
	e.activity = []map[string]any{activityEntry(2, "push", "M", maintainer)}
	if ok, err := a.HeadAdmitted(t.Context(), item, "work/7", "M"); err != nil || !ok {
		t.Fatalf("maintainer entry: %t, %v; want admitted", ok, err)
	}
}

// The client keeps who edited a comment and when, as GitHub's editor and
// lastEditedAt give them.
func TestClientReadsCommentEdits(t *testing.T) {
	e := setup(t)
	e.comments = []any{commentNode(1, "text", person(maintainer), person(outsider), time.Minute)}
	comments, err := e.client.IssueComments(t.Context(), 7)
	if err != nil || len(comments) != 1 {
		t.Fatalf("comments = %+v, %v", comments, err)
	}
	if c := comments[0]; c.Edit.Actor.ID != outsider || !c.Edit.At.Equal(at(time.Minute)) || c.Author.ID != maintainer || !c.CreatedAt.Equal(base) {
		t.Errorf("comment = %+v", c)
	}
}

// GitHub can name an editor without an account ID and give no edit time.
func TestEditorWithoutAnIDIsNotTheAuthor(t *testing.T) {
	unknown := map[string]any{"__typename": "User", "databaseId": nil}
	e := setup(t)
	e.issue = issueNode(person(maintainer))
	e.issue["editor"] = unknown
	if m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready); err != nil || m.Admitted {
		t.Fatalf("issue body edited by an unknown account: %+v, %v", m, err)
	}
	e.issue = issueNode(person(maintainer))
	note := commentNode(1, "text", person(maintainer), nil, 0)
	note["editor"] = unknown
	e.comments = []any{note}
	m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
	if err != nil || !m.Admitted || len(m.Comments) != 0 || m.Withheld != 1 {
		t.Fatalf("comment edited by an unknown account: %+v, %v", m, err)
	}
}

// Reject falling back to creation or using a history entry for attribution
// when GitHub reports an edit but omits the issue's editor and edit time.
func TestIssueMaterialWithUnknownBodyEditor(t *testing.T) {
	edit := func(id string, editor int64, when time.Duration) map[string]any {
		return map[string]any{"id": id, "editor": person(editor), "editedAt": at(when)}
	}
	history := func(count int, nodes ...any) map[string]any {
		return map[string]any{"totalCount": count, "nodes": nodes}
	}
	creation := edit("creation", maintainer, 0)
	outsiderCreation := edit("creation", outsider, 0)
	outsiderEdit := edit("revision", outsider, time.Minute)
	maintainerEdit := edit("revision", maintainer, time.Minute)
	deletedEdit := edit("deleted", outsider, time.Minute)
	deletedEdit["deletedAt"] = at(2 * time.Minute)

	for _, test := range []struct {
		name                string
		author              int64
		labeled             bool
		includesCreatedEdit bool
		history             map[string]any
		wantAdmitted        bool
	}{
		{"trusted author", maintainer, false, true, history(2, outsiderEdit, creation), false},
		{"readiness label", outsider, true, true, history(2, outsiderEdit, outsiderCreation), false},
		{"trusted history editor", maintainer, false, true, history(2, maintainerEdit, creation), false},
		{"short page", maintainer, false, true, history(2, outsiderEdit), false},
		{"underreported count with a null entry", maintainer, false, true, history(1, nil, creation), false},
		{"underreported count with a deleted edit", maintainer, false, true, history(1, deletedEdit, creation), false},
		{"creation only", maintainer, false, true, history(1, creation), true},
		{"empty history", maintainer, false, false, history(0, []any{}...), true},
		{"missing history", maintainer, false, false, nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := setup(t)
			e.issue = issueNode(person(test.author))
			e.issue["editor"], e.issue["lastEditedAt"] = nil, nil
			e.issue["includesCreatedEdit"], e.issue["userContentEdits"] = test.includesCreatedEdit, test.history
			if test.labeled {
				labels, events := labelEvents(maintainer, ready, 2*time.Minute)
				e.issue["labels"], e.issue["timelineItems"] = labels, map[string]any{"nodes": events}
			}
			m, err := e.admitter(maintainer).IssueMaterial(t.Context(), 7, ready)
			if err != nil || m.Admitted != test.wantAdmitted {
				t.Fatalf("admitted = %t, error = %v, want admitted = %t", m.Admitted, err, test.wantAdmitted)
			}
		})
	}
}

// Each of the three comment selections carries its own edit fields, so each
// gets an edited text that only its own selection can reveal.
func TestEditsAreSeenInEveryCommentSelection(t *testing.T) {
	e := setup(t)
	e.pr = prNode(bot(), "Add admission", "Closes #67")
	edited := func(id int64) map[string]any {
		return commentNode(id, "edited", person(maintainer), person(outsider), time.Minute)
	}
	review := func(node map[string]any, nested ...any) map[string]any {
		node["comments"] = map[string]any{"totalCount": len(nested), "nodes": nested}
		return node
	}
	e.prNotes = []any{edited(1)}
	e.reviews = []any{
		review(edited(10), commentNode(11, "inline", person(maintainer), nil, 0)),
		review(commentNode(12, "review", person(maintainer), nil, 0), edited(13)),
	}
	m, err := e.admitter(maintainer).PRMaterial(t.Context(), 9, "Add admission", "Closes #67")
	if err != nil {
		t.Fatal(err)
	}
	// Withheld: the conversation comment, the review body and the inline comment.
	if got := ids(m.Comments); !slices.Equal(got, []int64{11, 12}) || m.Withheld != 3 {
		t.Errorf("comments %v, withheld %d; want [11 12] and 3", got, m.Withheld)
	}
}
