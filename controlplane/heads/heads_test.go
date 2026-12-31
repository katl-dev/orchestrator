package heads

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

const (
	app       = int64(1)
	maintainr = int64(2)
	stranger  = int64(3)
	branch    = "work/1"
	ref       = "refs/heads/work/1"
)

type entry struct {
	ID    int64  `json:"id"`
	Ref   string `json:"ref"`
	After string `json:"after"`
	Type  string `json:"activity_type"`
	Actor *struct {
		ID int64 `json:"id"`
	} `json:"actor"`
}

func move(id int64, typ, after string, actor int64) entry {
	e := entry{ID: id, Ref: ref, After: after, Type: typ}
	e.Actor = &struct {
		ID int64 `json:"id"`
	}{actor}
	return e
}

// fake serves the activity endpoint from a response the test replaces.
type fake struct {
	mu       sync.Mutex
	byRef    map[string][]entry // Served by the exact ref requested.
	status   int
	hang     bool
	requests int
}

// set replaces what the item's own branch returns, and nothing else is served.
func (f *fake) set(status int, entries ...entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.byRef = status, map[string][]entry{ref: entries}
}

// setRef adds what GitHub returns for exactly the requested ref.
func (f *fake) setRef(requested string, entries ...entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byRef[requested] = entries
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

type env struct {
	*fake
	store *controlplane.Store
	heads *Attributor
	path  string
}

func setup(t *testing.T) *env {
	t.Helper()
	f := &fake{status: http.StatusOK, byRef: map[string][]entry{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/installation":
			_ = json.NewEncoder(w).Encode(map[string]int{"id": 123})
		case "/app/installations/123/access_tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "token", "expires_at": time.Now().Add(time.Hour)})
		case "/repos/o/r/activity":
			f.mu.Lock()
			f.requests++
			hang, status, response := f.hang, f.status, f.byRef[r.URL.Query().Get("ref")]
			f.mu.Unlock()
			if r.Header.Get("Authorization") != "Bearer token" {
				t.Errorf("activity Authorization = %q", r.Header.Get("Authorization"))
			}
			if hang {
				<-r.Context().Done()
				return
			}
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			_ = json.NewEncoder(w).Encode(response)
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
	return &env{fake: f, store: store, heads: New(store, client), path: path}
}

func trust(ids ...int64) func(int64) bool {
	return func(id int64) bool {
		for _, trusted := range ids {
			if id == trusted {
				return true
			}
		}
		return false
	}
}

var item = controlplane.IssueKey(1)

func (e *env) admit(t *testing.T, head string, trusted func(int64) bool) bool {
	t.Helper()
	ok, err := e.heads.Admit(t.Context(), item, branch, head, trusted)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func (e *env) activityRows(t *testing.T) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+e.path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM branch_activity").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAwayAndBackAdmitsTheTrustedCommitOnly(t *testing.T) {
	trusted := move(1, "push", "A", maintainr)
	away := move(2, "push", "B", stranger)
	back := move(3, "force_push", "A", stranger)
	for name, response := range map[string][]entry{
		"later moves shown": {back, away, trusted},
		"only trusted move": {trusted},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.set(http.StatusOK, response...)
			if !e.admit(t, "A", trust(app, maintainr)) {
				t.Error("A, chosen by a trusted account, is not admitted")
			}
			if e.admit(t, "B", trust(app, maintainr)) {
				t.Error("B, moved to only by an untrusted account, is admitted")
			}
		})
	}
}

func TestStaleResponseLeavesHeadWaitingUntilFresh(t *testing.T) {
	e := setup(t)
	e.set(http.StatusOK, move(2, "push", "B", stranger))
	if e.admit(t, "A", trust(maintainr)) {
		t.Fatal("A admitted from a response without the trusted move")
	}
	head, since, ok, err := e.store.HeadWait(t.Context(), item)
	if err != nil || !ok || head != "A" || since.IsZero() {
		t.Fatalf("head wait = (%q, %v, %t, %v), want A", head, since, ok, err)
	}
	e.set(http.StatusOK, move(2, "push", "B", stranger), move(1, "push", "A", maintainr))
	if !e.admit(t, "A", trust(maintainr)) {
		t.Fatal("A not admitted once the response shows the trusted move")
	}
	if _, _, ok, err := e.store.HeadWait(t.Context(), item); err != nil || ok {
		t.Fatalf("head wait after admission = (%t, %v), want cleared", ok, err)
	}
}

func TestUntrustedEntryAdmitsNothing(t *testing.T) {
	e := setup(t)
	e.set(http.StatusOK, move(1, "push", "A", stranger), func() entry {
		none := move(2, "push", "A", 0)
		none.Actor = nil
		return none
	}())
	if e.admit(t, "A", trust(app, maintainr)) {
		t.Fatal("untrusted or actorless entry admitted a head")
	}
}

func TestRemovingAccountWithdrawsItsEntries(t *testing.T) {
	e := setup(t)
	e.set(http.StatusOK, move(1, "push", "A", maintainr))
	if !e.admit(t, "A", trust(maintainr)) {
		t.Fatal("A not admitted")
	}
	// The read is skipped for admitted heads, so this call must come from the
	// stored entries with the narrowed list, then re-read and still refuse.
	before := e.count()
	if e.admit(t, "A", trust(app)) {
		t.Fatal("A still admitted after its account left the list")
	}
	if e.count() == before {
		t.Fatal("a head no longer admitted did not re-read the activity")
	}
	if !e.admit(t, "A", trust(app, maintainr)) {
		t.Fatal("A not admitted again when the account returns to the list")
	}
}

func TestUnrecordedTypesAdmitNothing(t *testing.T) {
	e := setup(t)
	e.set(http.StatusOK,
		move(1, "pr_merge", "A", maintainr),
		move(2, "merge_queue_merge", "A", maintainr),
		move(4, "branch_deletion", "A", maintainr))
	if e.admit(t, "A", trust(maintainr)) {
		t.Fatal("head admitted from an unrecorded type")
	}
	if n := e.activityRows(t); n != 0 {
		t.Fatalf("recorded %d entries, want none", n)
	}
	// The store refuses an unrecorded type itself.
	err := e.store.RecordBranchActivity(t.Context(), []controlplane.ActivityEntry{
		{ID: 9, ActorID: maintainr, Ref: ref, After: "A", Type: "pr_merge"},
	})
	if err == nil {
		t.Fatal("store recorded a pr_merge entry")
	}
}

func TestEntriesAdmitOnlyTheirOwnBranch(t *testing.T) {
	e := setup(t)
	sibling := move(3, "push", "A", maintainr)
	sibling.Ref = ref + "-x"
	// A response that carries another ref's entry is not recorded.
	e.set(http.StatusOK, sibling)
	if e.admit(t, "A", trust(maintainr)) || e.activityRows(t) != 0 {
		t.Fatal("an entry for another ref was recorded or admitted")
	}
	// An entry recorded for this branch does not admit the same commit on a
	// sibling branch, whose own response is empty.
	e.set(http.StatusOK, move(1, "push", "A", maintainr))
	if !e.admit(t, "A", trust(maintainr)) {
		t.Fatal("trusted move to A not admitted")
	}
	e.set(http.StatusOK)
	other := controlplane.IssueKey(2)
	ok, err := e.heads.Admit(t.Context(), other, branch+"-x", "A", trust(maintainr))
	if err != nil || ok {
		t.Fatalf("sibling branch at A = (%t, %v), want waiting", ok, err)
	}
	if head, _, waiting, err := e.store.HeadWait(t.Context(), other); err != nil || !waiting || head != "A" {
		t.Fatalf("sibling head wait = (%q, %t, %v), want A", head, waiting, err)
	}
	// GitHub returns the sibling's trusted move only for the sibling's own
	// ref, so the read must ask for exactly that ref.
	e.setRef(ref+"-x", sibling)
	if ok, err := e.heads.Admit(t.Context(), other, branch+"-x", "A", trust(maintainr)); err != nil || !ok {
		t.Fatalf("sibling branch with its own trusted move = (%t, %v), want admitted", ok, err)
	}
	if !e.admit(t, "A", trust(maintainr)) {
		t.Fatal("first branch no longer admits A from its stored entry")
	}
}

func TestRepeatReadRecordsEachEntryOnce(t *testing.T) {
	e := setup(t)
	e.set(http.StatusOK, move(1, "push", "A", stranger), move(2, "branch_creation", "B", stranger))
	for range 2 {
		e.admit(t, "C", trust(maintainr))
	}
	if n := e.activityRows(t); n != 2 {
		t.Fatalf("recorded %d entries after two reads, want 2", n)
	}
}

func TestFailedReadAdmitsNothingAndWaits(t *testing.T) {
	e := setup(t)
	e.set(http.StatusInternalServerError)
	ok, err := e.heads.Admit(t.Context(), item, branch, "A", trust(maintainr))
	if ok || err == nil {
		t.Fatalf("admit after failed read = (%t, %v), want refusal with an error", ok, err)
	}
	head, _, waiting, err := e.store.HeadWait(t.Context(), item)
	if err != nil || !waiting || head != "A" {
		t.Fatalf("head wait = (%q, %t, %v), want A", head, waiting, err)
	}
}

func TestReadOutlivingDeadlineStillRecordsWait(t *testing.T) {
	e := setup(t)
	e.hang = true
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	ok, err := e.heads.Admit(ctx, item, branch, "A", trust(maintainr))
	if ok || err == nil {
		t.Fatalf("admit after expired deadline = (%t, %v), want refusal with an error", ok, err)
	}
	head, _, waiting, err := e.store.HeadWait(t.Context(), item)
	if err != nil || !waiting || head != "A" {
		t.Fatalf("head wait = (%q, %t, %v), want A", head, waiting, err)
	}
}

func TestRunnerPushAdmitsWithoutReadingGitHub(t *testing.T) {
	e := setup(t)
	grant := func() string {
		record, err := e.store.GrantAttempt(t.Context(), controlplane.Grant{WorkItem: "1", Role: "implementer", WritesBranch: true, Branch: "wi-1"})
		if err != nil {
			t.Fatal(err)
		}
		return record.ID
	}
	push := func(attempt string, number int64, commit string, want controlplane.PushOutcome) {
		t.Helper()
		outcome, _, err := e.store.RecordPush(t.Context(), controlplane.Push{AttemptID: attempt, Number: number, Commit: commit, Kind: controlplane.PushPassing})
		if err != nil || outcome != want {
			t.Fatalf("record push of %s = (%q, %v), want %q", commit, outcome, err, want)
		}
	}
	first := grant()
	push(first, 1, "A", controlplane.PushPending)
	if err := e.store.RecordPushOutcome(t.Context(), first, 1, controlplane.PushMoved); err != nil {
		t.Fatal(err)
	}
	if !e.admit(t, "A", trust()) || e.count() != 0 {
		t.Fatalf("moved push not admitted without a read (requests %d)", e.count())
	}

	// A failed compare moved no branch, but the runner pushed the commit under
	// its lease, so the commit is attributed once it becomes the head.
	push(first, 2, "C", controlplane.PushPending)
	if err := e.store.RecordPushOutcome(t.Context(), first, 2, controlplane.PushCompareFailed); err != nil {
		t.Fatal(err)
	}
	if !e.admit(t, "C", trust()) || e.count() != 0 {
		t.Fatalf("compare-failed push not admitted without a read (requests %d)", e.count())
	}

	// A superseded writer's push is held and still names its commit.
	grant()
	push(first, 3, "H", controlplane.PushHeld)
	if !e.admit(t, "H", trust()) || e.count() != 0 {
		t.Fatalf("held push not admitted without a read (requests %d)", e.count())
	}

	// A commit no runner pushed stays unadmitted.
	e.set(http.StatusOK)
	if e.admit(t, "U", trust(app, maintainr)) {
		t.Fatal("a commit with no push and no trusted entry was admitted")
	}
}

func TestPushToBranchRequeuesItemsWaitingOnIt(t *testing.T) {
	e := setup(t)
	e.set(http.StatusOK)
	other := controlplane.IssueKey(2)
	if ok, err := e.heads.Admit(t.Context(), item, branch, "A", trust(maintainr)); err != nil || ok {
		t.Fatalf("admit = (%t, %v), want waiting", ok, err)
	}
	e.setRef(ref + "-x")
	if ok, err := e.heads.Admit(t.Context(), other, branch+"-x", "B", trust(maintainr)); err != nil || ok {
		t.Fatalf("admit sibling = (%t, %v), want waiting", ok, err)
	}
	var queued []controlplane.Key
	defer e.store.Subscribe(func(key controlplane.Key) { queued = append(queued, key) })()
	if err := e.store.RequeueHeadWaits(t.Context(), branch); err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 || queued[0] != item {
		t.Fatalf("requeued %v, want only %v", queued, item)
	}
	// An item whose head was attributed no longer waits.
	e.set(http.StatusOK, move(1, "push", "A", maintainr))
	e.admit(t, "A", trust(maintainr))
	queued = nil
	if err := e.store.RequeueHeadWaits(t.Context(), branch); err != nil || len(queued) != 0 {
		t.Fatalf("requeued %v (%v) after admission, want none", queued, err)
	}
}

// The store has one connection, so a trust check that waits on something else,
// such as the App's account lookup, must not run while the store is held.
func TestTrustIsCheckedAfterTheStoreIsReleased(t *testing.T) {
	e := setup(t)
	e.set(http.StatusOK, move(1, "push", "A", maintainr))
	if !e.admit(t, "A", trust(maintainr)) {
		t.Fatal("the trusted move did not admit the commit")
	}
	var storeErr error
	trusted := func(id int64) bool {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, storeErr = e.store.Get(ctx, item)
		return id == maintainr
	}
	if ok, err := e.store.HeadAdmitted(t.Context(), ref, "A", trusted); err != nil || !ok {
		t.Fatalf("HeadAdmitted = %t, %v", ok, err)
	}
	if storeErr != nil {
		t.Fatalf("the store was unavailable while trust was checked: %v", storeErr)
	}
}
