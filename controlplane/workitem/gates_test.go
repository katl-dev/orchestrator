package workitem

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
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
)

const gateTarget = `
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
[gates.vm]
checks = [{base = "release/*", name = "CI"}]
label = {name = "vmtest", paths = ["**/disk.*"]}
timeout = "1h"
`

const gateTargetWithPaths = gateTarget + "paths = [\"nodes/**\"]\n"

const (
	initialGateHead = "2222222222222222222222222222222222222222"
	firstGateHead   = "3333333333333333333333333333333333333333"
	secondGateHead  = "4444444444444444444444444444444444444444"
)

type gateAPI struct {
	t  *testing.T
	mu sync.Mutex

	base, baseOID, state, head string
	pr, issue                  int
	diffs                      map[string][]string
	labels                     []string
	checkRuns                  []map[string]any
	comments                   []map[string]any
	activity                   []map[string]any
	compared, writes           []string
	fail                       string
	onLabel                    func()
	extra                      func(http.ResponseWriter, *http.Request) bool
}

func (g *gateAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch r.URL.Path {
	case "/app":
		g.reply(w, map[string]any{"slug": "seter"})
	case "/users/seter[bot]":
		g.reply(w, map[string]any{"id": botAccount})
	case "/repos/o/r/installation":
		g.reply(w, map[string]any{"id": 123})
	case "/app/installations/123/access_tokens":
		g.reply(w, map[string]any{"token": "test-token", "expires_at": time.Now().Add(time.Hour)})
	case "/repos/o/r/git/ref/heads/" + Branch(issueNumber):
		g.reply(w, map[string]any{"object": map[string]string{"sha": g.head}})
	case "/graphql":
		g.graph(w, r)
	case "/repos/o/r/issues/41/labels":
		g.handleLabels(w, r)
	case "/repos/o/r/activity":
		if r.Method != http.MethodGet || r.URL.Query().Get("ref") != "refs/heads/"+Branch(issueNumber) {
			g.t.Errorf("unexpected activity request %s %s", r.Method, r.URL)
		}
		g.reply(w, g.activity)
	default:
		if r.Method == http.MethodPost && r.URL.Path == fmt.Sprintf("/repos/o/r/issues/%d/comments", g.pr) {
			var request struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				g.t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			id := 100 + len(g.comments)
			g.comments = append(g.comments, map[string]any{
				"fullDatabaseId": fmt.Sprint(id),
				"body":           request.Body,
				"author":         map[string]any{"__typename": "Bot", "databaseId": botAccount},
			})
			g.reply(w, map[string]any{"id": id})
			return
		}
		if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/comments/") {
			var request struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				g.t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, comment := range g.comments {
				if r.URL.Path == "/repos/o/r/issues/comments/"+comment["fullDatabaseId"].(string) {
					comment["body"] = request.Body
					g.reply(w, comment)
					return
				}
			}
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/commits/"+g.head+"/check-runs" && g.checkRuns != nil && r.URL.Query().Get("check_name") == "" {
			g.reply(w, map[string]any{"check_runs": g.checkRuns})
			return
		}
		base := g.base
		if g.baseOID != "" {
			base = g.baseOID
		}
		for commit, paths := range g.diffs {
			if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/compare/"+base+"..."+commit {
				g.compared = append(g.compared, commit)
				if g.fail == "compare" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				files := make([]map[string]string, 0, len(paths))
				for _, path := range paths {
					files = append(files, map[string]string{"filename": path})
				}
				g.reply(w, map[string]any{"files": files})
				return
			}
		}
		if g.extra == nil || !g.extra(w, r) {
			g.t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}
}

func (g *gateAPI) graph(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Query     string
		Variables struct {
			Branch string
			Number int
			Input  struct {
				RefUpdates []struct{ Name, BeforeOID, AfterOID string }
			}
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		g.t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch {
	case strings.Contains(request.Query, "query PRComments"):
		if request.Variables.Number != g.pr {
			g.t.Errorf("comment lookup for PR %d, want %d", request.Variables.Number, g.pr)
		}
		g.reply(w, map[string]any{"data": map[string]any{"repository": map[string]any{
			"pullRequest": map[string]any{"comments": map[string]any{"nodes": g.comments}},
		}}})
	case strings.Contains(request.Query, "query BranchPRs"):
		if request.Variables.Branch != Branch(g.issue) {
			g.t.Errorf("PR lookup for branch %q", request.Variables.Branch)
		}
		if g.fail == "pull requests" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		g.reply(w, map[string]any{"data": map[string]any{"repository": map[string]any{
			"pullRequests": map[string]any{"nodes": []map[string]any{
				{
					"number":      g.pr,
					"state":       g.state,
					"headRefOid":  g.head,
					"baseRefName": g.base,
					"baseRefOid":  g.baseOID,
					"author":      map[string]any{"__typename": "Bot", "databaseId": botAccount},
				},
			}},
		}}})
	case strings.Contains(request.Query, "query RepositoryID"):
		g.reply(w, map[string]any{"data": map[string]any{"repository": map[string]string{"id": "repo"}}})
	case strings.Contains(request.Query, "mutation UpdateRefs"):
		g.writes = append(g.writes, "updateRefs")
		updates := request.Variables.Input.RefUpdates
		if len(updates) != 1 || updates[0].Name != "refs/heads/"+Branch(issueNumber) || updates[0].BeforeOID != g.head {
			g.t.Errorf("unexpected ref update %+v at head %q", updates, g.head)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if g.fail == "updateRefs" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		g.head = updates[0].AfterOID
		g.reply(w, map[string]any{"data": map[string]any{"updateRefs": map[string]any{}}})
	default:
		g.t.Errorf("unexpected query %q", request.Query)
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (g *gateAPI) handleLabels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if g.fail == "read labels" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		labels := make([]map[string]string, 0, len(g.labels))
		for _, label := range g.labels {
			labels = append(labels, map[string]string{"name": label})
		}
		g.reply(w, labels)
	case http.MethodPost:
		var request struct{ Labels []string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Labels) != 1 {
			g.t.Errorf("invalid label POST %+v, error %v", request, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		g.writes = append(g.writes, request.Labels[0])
		if g.fail == "write label" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		g.labels = append(g.labels, request.Labels[0])
		if g.onLabel != nil {
			g.onLabel()
		}
	default:
		g.t.Errorf("unexpected label method %s", r.Method)
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (g *gateAPI) reply(w http.ResponseWriter, data any) {
	if err := json.NewEncoder(w).Encode(data); err != nil {
		g.t.Error(err)
	}
}

type gateFixture struct {
	t       *testing.T
	store   *controlplane.Store
	leases  *controlplane.Leases
	client  *github.Client
	api     *gateAPI
	attempt string
	key     controlplane.Key
}

func newGateFixture(t *testing.T, api *gateAPI) gateFixture {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "seter.db")
	if _, err := controlplane.Init(ctx, path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(ctx, path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	work := controlplane.IssueKey(issueNumber)
	attempt, err := store.GrantAttempt(ctx, controlplane.Grant{
		Runner:       "worker",
		Grace:        time.Hour,
		WorkItem:     work.ID,
		Role:         implementer,
		Profile:      "fixture/write/medium",
		WritesBranch: true,
		Branch:       Branch(issueNumber),
		StartHead:    initialGateHead,
	})
	if err != nil {
		t.Fatal(err)
	}
	api.t, api.head, api.pr, api.issue = t, initialGateHead, 41, issueNumber
	return gateFixture{
		t:       t,
		store:   store,
		leases:  controlplane.NewLeases(store, controlplane.LeaseConfig{}),
		client:  newGateClient(t, api),
		api:     api,
		attempt: attempt.ID,
		key:     work,
	}
}

func newGateClient(t *testing.T, api *gateAPI) *github.Client {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	client, err := github.NewClient(server.URL, "o/r", "42", pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func (f gateFixture) configure(config string) {
	f.t.Helper()
	if err := f.store.RecordTarget([]byte(config), defaultHead); err != nil {
		f.t.Fatal(err)
	}
}

func (f gateFixture) push(number int64, before, commit string) {
	f.t.Helper()
	outcome, move, err := f.store.RecordPush(f.t.Context(), controlplane.Push{
		AttemptID: f.attempt,
		Number:    number,
		Commit:    commit,
		Replaces:  before,
		Kind:      controlplane.PushPassing,
	})
	if err != nil || !move || outcome != controlplane.PushPending {
		f.t.Fatalf("record push = (%q, %t, %v)", outcome, move, err)
	}
}

func (f gateFixture) pass(wantOutcome controlplane.PushOutcome, wantHead string, wantWrites ...string) {
	f.t.Helper()
	// Recreating the reconciler discards in-memory backoff between passes.
	r := newReconciler(f.store, f.leases, nil, f.client, nil, nil, nil)
	wait, err := r.reconcile(f.t.Context(), f.key)
	if err != nil || (wait > 0) != (wantOutcome == controlplane.PushPending) {
		f.t.Fatalf("reconcile = (%v, %v), want outcome %q", wait, err, wantOutcome)
	}
	pushes, err := f.store.Pushes(f.t.Context(), f.attempt)
	if err != nil || len(pushes) == 0 || pushes[len(pushes)-1].Outcome != wantOutcome {
		f.t.Fatalf("pushes = (%+v, %v), want last push %q", pushes, err, wantOutcome)
	}
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	if f.api.head != wantHead || !slices.Equal(f.api.writes, wantWrites) {
		f.t.Fatalf("head %q, writes %v, want head %q, writes %v", f.api.head, f.api.writes, wantHead, wantWrites)
	}
}

// Opposite diffs on the PR head and pushed commit reject reading the PR's
// current files or comparing the current head instead of the new one.
func TestGateLabelsBeforeBranchMove(t *testing.T) {
	for _, test := range []struct {
		name, base, state string
		paths, prior      []string
		labels            []string
		wantCompare       bool
		wantLabel         bool
	}{
		{"pushed head matches", "release/1", "OPEN", []string{"nodes/disk.nix"}, []string{"nodes/doc.md"}, nil, true, true},
		{"only current head matches", "release/1", "OPEN", []string{"nodes/doc.md"}, []string{"nodes/disk.nix"}, []string{"vmtest"}, true, false},
		{"gate paths miss", "release/1", "OPEN", []string{"docs/disk.nix"}, nil, nil, true, false},
		{"gate checks miss base", "main", "OPEN", []string{"nodes/disk.nix"}, nil, nil, false, false},
		{"label already present", "release/1", "OPEN", []string{"nodes/disk.nix"}, nil, []string{"VMTEST"}, true, false},
		{"no open pull request", "release/1", "CLOSED", []string{"nodes/disk.nix"}, nil, nil, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := &gateAPI{
				base:   test.base,
				state:  test.state,
				labels: slices.Clone(test.labels),
				diffs:  map[string][]string{initialGateHead: test.prior, firstGateHead: test.paths},
			}
			f := newGateFixture(t, api)
			if test.state == "OPEN" {
				f.configure(gateTargetWithPaths)
			}
			f.push(1, initialGateHead, firstGateHead)
			writes := []string{"updateRefs"}
			wantLabels := test.labels
			if test.wantLabel {
				writes = []string{"vmtest", "updateRefs"}
				wantLabels = []string{"vmtest"}
			}
			f.pass(controlplane.PushMoved, firstGateHead, writes...)
			api.mu.Lock()
			defer api.mu.Unlock()
			var wantCompared []string
			if test.wantCompare {
				wantCompared = []string{firstGateHead}
			}
			if !slices.Equal(api.compared, wantCompared) || !slices.Equal(api.labels, wantLabels) {
				t.Fatalf("compared %v, labels %v, want compared %v, labels %v", api.compared, api.labels, wantCompared, wantLabels)
			}
		})
	}
	t.Run("shared label removed before move", func(t *testing.T) {
		api := &gateAPI{base: "release/1", state: "OPEN", diffs: map[string][]string{firstGateHead: {"nodes/disk.nix"}}}
		// A live read alone would allow the second gate to restore the label.
		api.onLabel = func() { api.labels = nil }
		f := newGateFixture(t, api)
		f.configure(gateTargetWithPaths + `
[gates.disk]
checks = [{base = "release/*", name = "Disk CI"}]
label = {name = "vmtest", paths = ["**/disk.*"]}
timeout = "1h"
`)
		f.push(1, initialGateHead, firstGateHead)
		f.pass(controlplane.PushMoved, firstGateHead, "vmtest", "updateRefs")
	})
}

func TestGateLabelReturnsOnLaterMatchingHead(t *testing.T) {
	api := &gateAPI{
		base:  "release/1",
		state: "OPEN",
		diffs: map[string][]string{firstGateHead: {"docs/disk.nix"}, secondGateHead: {"docs/disk.nix"}},
	}
	f := newGateFixture(t, api)
	f.configure(gateTarget)
	f.push(1, initialGateHead, firstGateHead)
	f.pass(controlplane.PushMoved, firstGateHead, "vmtest", "updateRefs")
	api.mu.Lock()
	api.labels = nil
	api.mu.Unlock()
	f.push(2, firstGateHead, secondGateHead)
	f.pass(controlplane.PushMoved, secondGateHead, "vmtest", "updateRefs", "vmtest", "updateRefs")
}

// Reject moving on a failed read or write, and posting a label twice when a
// prior pass applied it but could not finish updating the branch.
func TestGateLabelRetriesPendingPush(t *testing.T) {
	for _, test := range []struct {
		failure     string
		firstWrites []string
		retryWrites []string
	}{
		{"pull requests", nil, []string{"vmtest", "updateRefs"}},
		{"compare", nil, []string{"vmtest", "updateRefs"}},
		{"read labels", nil, []string{"vmtest", "updateRefs"}},
		{"write label", []string{"vmtest"}, []string{"vmtest", "vmtest", "updateRefs"}},
		{"updateRefs", []string{"vmtest", "updateRefs"}, []string{"vmtest", "updateRefs", "updateRefs"}},
		{"no configuration", nil, []string{"vmtest", "updateRefs"}},
	} {
		t.Run(test.failure, func(t *testing.T) {
			api := &gateAPI{
				base:  "release/1",
				state: "OPEN",
				fail:  test.failure,
				diffs: map[string][]string{firstGateHead: {"nodes/disk.nix"}},
			}
			f := newGateFixture(t, api)
			if test.failure != "no configuration" {
				f.configure(gateTarget)
			}
			f.push(1, initialGateHead, firstGateHead)
			f.pass(controlplane.PushPending, initialGateHead, test.firstWrites...)
			if test.failure == "no configuration" {
				f.configure(gateTarget)
			}
			api.mu.Lock()
			api.fail = ""
			api.mu.Unlock()
			f.pass(controlplane.PushMoved, firstGateHead, test.retryWrites...)
		})
	}
}

func TestGateLabelRemainsWhenFenceClosesDuringWrite(t *testing.T) {
	api := &gateAPI{base: "release/1", state: "OPEN", diffs: map[string][]string{firstGateHead: {"nodes/disk.nix"}}}
	f := newGateFixture(t, api)
	api.mu.Lock()
	api.onLabel = func() {
		if _, err := f.store.ExpireAttempt(t.Context(), f.attempt); err != nil {
			t.Error(err)
		}
	}
	api.mu.Unlock()
	f.configure(gateTarget)
	f.push(1, initialGateHead, firstGateHead)
	f.pass(controlplane.PushHeld, initialGateHead, "vmtest")
}

// All returned paths miss both globs. A truncated diff still requires the
// gate and its label, and labelled gates are visited in name order.
func TestGateLabelsForTruncatedDiff(t *testing.T) {
	paths := make([]string, 300)
	for i := range paths {
		paths[i] = fmt.Sprintf("docs/file-%d", i)
	}
	api := &gateAPI{base: "release/1", state: "OPEN", diffs: map[string][]string{firstGateHead: paths}}
	f := newGateFixture(t, api)
	f.configure(gateTargetWithPaths + `
[gates.earlier]
checks = [{base = "release/*", name = "Earlier CI"}]
label = {name = "extra", paths = ["missing/**"]}
timeout = "1h"
`)
	f.push(1, initialGateHead, firstGateHead)
	f.pass(controlplane.PushMoved, firstGateHead, "extra", "vmtest", "updateRefs")
}
