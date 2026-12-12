package workitem

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/ownpaths"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/target"
)

type submittedReview struct {
	account       int64
	state, commit string
	order         int
}

type ownPathPass struct {
	reviews  []submittedReview
	approved bool
}

// Exercise rule 15 with store-backed code review evidence and fresh GitHub
// reviews. This rejects deciding from any approval, cached verdicts, or just
// the new names in the head's tree.
func TestObserveOwnPathApproval(t *testing.T) {
	const ownFile = "roles/author.md"
	approve := submittedReview{7, "APPROVED", "head", 1}
	earlier := submittedReview{7, "APPROVED", "earlier", 1}
	none := ownPathPass{reviews: []submittedReview{}}
	approved := ownPathPass{[]submittedReview{approve}, true}
	for _, tc := range []struct {
		name                 string
		before, after        string
		headTree, reviewTree string
		disabled             bool
		own                  bool
		passes               []ownPathPass
	}{
		{
			name:   "trusted approval read on the next pass",
			after:  ownFile,
			own:    true,
			passes: []ownPathPass{none, approved},
		},
		{
			name:       "earlier commit carries the same change",
			after:      ownFile,
			reviewTree: "same",
			own:        true,
			passes:     []ownPathPass{{[]submittedReview{earlier}, true}},
		},
		{
			name:       "earlier commit changes a different blob",
			after:      ownFile,
			reviewTree: "different",
			own:        true,
			passes:     []ownPathPass{{[]submittedReview{earlier}, false}},
		},
		{
			name:   "later comment leaves approval in force",
			after:  ownFile,
			own:    true,
			passes: []ownPathPass{approved, {[]submittedReview{approve, {7, "COMMENTED", "head", 2}}, true}},
		},
		{
			name:   "dismissal withdraws approval even if returned before the older review",
			after:  ownFile,
			own:    true,
			passes: []ownPathPass{approved, {[]submittedReview{{7, "DISMISSED", "head", 2}, approve}, false}},
		},
		{
			name:   "later request by the approver withdraws approval",
			after:  ownFile,
			own:    true,
			passes: []ownPathPass{approved, {[]submittedReview{approve, {7, "CHANGES_REQUESTED", "head", 2}}, false}},
		},
		{
			name:   "later request by another trusted account blocks approval",
			after:  ownFile,
			own:    true,
			passes: []ownPathPass{approved, {[]submittedReview{approve, {8, "CHANGES_REQUESTED", "head", 2}}, false}},
		},
		{
			name:   "untrusted and App approvals count for nothing",
			after:  ownFile,
			own:    true,
			passes: []ownPathPass{{[]submittedReview{{9, "APPROVED", "head", 1}, {botAccount, "APPROVED", "head", 2}}, false}},
		},
		{
			name:   "null commit covers nothing",
			after:  ownFile,
			own:    true,
			passes: []ownPathPass{{[]submittedReview{{7, "APPROVED", "", 1}}, false}},
		},
		{
			name:     "truncated head requires approval on that commit",
			after:    ownFile,
			headTree: "truncated",
			own:      true,
			passes:   []ownPathPass{none, {[]submittedReview{earlier}, false}, approved},
		},
		{
			name:     "unreadable head requires approval on that commit",
			after:    ownFile,
			headTree: "missing",
			own:      true,
			passes:   []ownPathPass{none, {[]submittedReview{earlier}, false}, approved},
		},
		{
			name:       "truncated earlier change cannot carry approval",
			after:      ownFile,
			reviewTree: "truncated",
			own:        true,
			passes:     []ownPathPass{{[]submittedReview{earlier}, false}, {[]submittedReview{earlier, {8, "APPROVED", "head", 2}}, true}},
		},
		{
			name:       "unreadable earlier change cannot carry approval",
			after:      ownFile,
			reviewTree: "missing",
			own:        true,
			passes:     []ownPathPass{{[]submittedReview{earlier}, false}},
		},
		{
			name:   "rename out of own paths still requires approval",
			before: ownFile,
			after:  "docs/author.md",
			own:    true,
			passes: []ownPathPass{none, approved},
		},
		{
			name:   "unrelated path skips reviews",
			after:  "docs/guide.md",
			passes: []ownPathPass{{}},
		},
		{
			name:     "no own paths configured skips GitHub",
			after:    ownFile,
			disabled: true,
			passes:   []ownPathPass{{}},
		},
		{
			name:   "configured own paths protect the configuration file",
			after:  target.ConfigPath,
			own:    true,
			passes: []ownPathPass{none, approved},
		},
		{
			name:     "configuration file requires no approval with own paths disabled",
			after:    target.ConfigPath,
			disabled: true,
			passes:   []ownPathPass{{}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			if !tc.disabled {
				config := testTargetConfig + "\n[orchestrator]\npaths = [\"roles/**\"]\n"
				if err := f.store.RecordTarget([]byte(config), defaultHead); err != nil {
					t.Fatal(err)
				}
			}
			f.repo.prs = []github.PR{{Number: 42, HeadOID: "head", State: "OPEN"}}
			if err := RecordReview(ctx, f.store, issueNumber, 1, "head", review.Approve); err != nil {
				t.Fatal(err)
			}
			_, item := f.phase("admitted")
			cfg, _, _ := f.store.Target()
			fake := &approvalGitHub{
				t: t, before: tc.before, after: tc.after, headTree: tc.headTree,
				reviewTree: tc.reviewTree, disabled: tc.disabled,
			}
			client := workItemGitHub(t, fake.serveHTTP)
			admitter := admission.New(github.NewCache(client, nil, nil), client, nil, []int64{7, 8, botAccount})
			f.ownPaths = ownpaths.New(client, admitter)
			for _, pass := range tc.passes {
				fake.pass.Store(&pass)
				facts, err := f.observe(ctx, f.key, item, cfg)
				if err != nil {
					t.Fatal(err)
				}
				if facts.OwnPaths != tc.own || facts.MaintainerApproved != pass.approved {
					t.Errorf("reviews %v gave own paths %v and approval %v, want %v and %v",
						pass.reviews, facts.OwnPaths, facts.MaintainerApproved, tc.own, pass.approved)
				}
				facts.ChecksPassed, facts.NitsSettled = true, true
				want := ReadyToMerge
				if tc.own && !pass.approved {
					want = WaitChecks
				}
				if phase, rule := Compute(facts); phase != want {
					t.Errorf("reviews %v gave phase %q (rule %d), want %q", pass.reviews, phase, rule, want)
				}
			}
		})
	}
}

type approvalGitHub struct {
	t                    *testing.T
	before, after        string
	headTree, reviewTree string
	disabled             bool
	pass                 atomic.Pointer[ownPathPass]
}

func (g *approvalGitHub) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var body string
	switch r.URL.Path {
	case "/graphql":
		body = g.graphResponse(r)
	case "/repos/o/r/compare/live-default...head", "/repos/o/r/compare/live-default...earlier":
		body = `{"merge_base_commit":{"sha":"base","commit":{"tree":{"sha":"base-tree"}}}}`
	case "/repos/o/r/git/trees/base-tree":
		body = treeResponse(g.before, "blob")
	case "/repos/o/r/git/trees/head-tree", "/repos/o/r/git/trees/same":
		body = treeResponse(g.after, "blob")
	case "/repos/o/r/git/trees/different":
		body = treeResponse(g.after, "different-blob")
	case "/repos/o/r/git/trees/truncated":
		body = `{"tree":[],"truncated":true}`
	case "/repos/o/r/git/trees/missing":
		http.NotFound(w, r)
		return
	}
	if body == "" {
		g.t.Errorf("unexpected GitHub request %s", r.URL)
		http.NotFound(w, r)
		return
	}
	if _, err := io.WriteString(w, body); err != nil {
		g.t.Error(err)
	}
}

func (g *approvalGitHub) graphResponse(r *http.Request) string {
	var req struct {
		Query     string
		Variables struct {
			Commit string
			Number int
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		g.t.Error(err)
		return ""
	}
	if !g.disabled && strings.HasPrefix(req.Query, "query CommitChange(") {
		var tree string
		switch req.Variables.Commit {
		case "head":
			tree = g.headTree
			if tree == "" {
				tree = "head-tree"
			}
		case "earlier":
			// A review of this head takes precedence over any older approval.
			for _, review := range g.pass.Load().reviews {
				if review.commit == "head" && review.state == "APPROVED" {
					g.t.Error("read an earlier change despite an approval of the head")
				}
			}
			tree = g.reviewTree
		}
		if tree != "" {
			return fmt.Sprintf(`{"data":{"repository":{"defaultBranchRef":{"target":{"oid":"live-default"}},"object":{"tree":{"oid":%q}}}}}`, tree)
		}
	}
	if strings.HasPrefix(req.Query, "query Reviews(") && req.Variables.Number == 42 {
		if reviews := g.pass.Load().reviews; reviews != nil {
			nodes := make([]string, 0, len(reviews))
			for i, review := range reviews {
				commit := "null"
				if review.commit != "" {
					commit = fmt.Sprintf(`{"oid":%q}`, review.commit)
				}
				submitted := time.Unix(int64(review.order), 0).UTC().Format(time.RFC3339)
				nodes = append(nodes, fmt.Sprintf(`{"fullDatabaseId":"%d","state":%q,"submittedAt":%q,"author":{"databaseId":%d},"commit":%s}`,
					i+1, review.state, submitted, review.account, commit))
			}
			return `{"data":{"repository":{"pullRequest":{"reviews":{"nodes":[` + strings.Join(nodes, ",") + `]}}}}}`
		}
	}
	g.t.Errorf("unexpected GraphQL request %q with variables %+v", req.Query, req.Variables)
	return ""
}

func treeResponse(path, blob string) string {
	if path == "" {
		return `{"tree":[],"truncated":false}`
	}
	return fmt.Sprintf(`{"tree":[{"path":%q,"mode":"100644","type":"blob","sha":%q}],"truncated":false}`, path, blob)
}
