package control

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// CriticalPath reports the issues in work order, or the cycles they reach.
type CriticalPath struct {
	Path   []IssueState `json:"path"`
	Cycles []CycleState `json:"cycles"`
}

// waitGraph is immutable after publication. Edges and issues use IDs because
// an external blocker can share a number with an issue in the open listing.
type waitGraph struct {
	listed map[int]int64
	nodes  map[int64]github.Issue
	edges  map[int64][]int64
}

func newWaitGraph(list []github.Issue, localEdges map[int][]int, blockersOf map[int][]github.Issue) *waitGraph {
	g := &waitGraph{
		listed: make(map[int]int64, len(list)),
		nodes:  make(map[int64]github.Issue, len(list)),
		edges:  make(map[int64][]int64, len(list)),
	}
	for _, i := range list {
		g.listed[i.Number] = i.ID
		g.nodes[i.ID] = i
	}
	for _, i := range list {
		var edges []int64
		for _, n := range localEdges[i.Number] {
			if id, listed := g.listed[n]; listed {
				edges = append(edges, id)
			}
		}
		for _, b := range blockersOf[i.Number] {
			if _, known := g.nodes[b.ID]; !known {
				g.nodes[b.ID] = b
			}
			edges = append(edges, b.ID)
		}
		slices.SortFunc(edges, func(a, b int64) int {
			if order := cmp.Compare(g.nodes[a].Number, g.nodes[b].Number); order != 0 {
				return order
			}
			return cmp.Compare(a, b)
		})
		g.edges[i.ID] = slices.Compact(edges)
	}
	return g
}

// criticalPathLocked resolves a listed target against the current graph and
// status rows. The caller holds mu.
func (s *Kindling) criticalPathLocked(g *waitGraph, target int64) CriticalPath {
	chain, cycles := issues.LongestChain(target, g.edges)
	var result CriticalPath
	for _, cycle := range cycles {
		result.Cycles = append(result.Cycles, renderCycle(cycle, g.nodes, "waits for"))
	}
	for _, id := range chain {
		i := g.nodes[id]
		listedID, found := g.listed[i.Number]
		listed := found && listedID == id
		row := IssueState{Number: i.Number, Action: actNone.String(), Reason: "not looked at yet"}
		onHold := false
		if listed {
			if observed, ok := s.status[i.Number]; ok {
				result.Path = append(result.Path, observed)
				continue
			}
			row.Title = i.Title
			onHold = issue.Held(i, s.listedPRs[i.Number])
		}
		if why, out := s.classify(i, listed, listed && s.selected[i.Number], false, onHold); out {
			row.Reason = "not worked: " + why.reason()
		}
		result.Path = append(result.Path, row)
	}
	return result
}

func (s *Kindling) serveCriticalPath(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("issue"))
	if err != nil || n <= 0 {
		http.Error(w, "issue number must be a positive integer", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	g := s.waitGraph
	if g == nil {
		s.mu.Unlock()
		http.Error(w, "no complete issue graph yet", http.StatusServiceUnavailable)
		return
	}
	id, listed := g.listed[n]
	var result CriticalPath
	if listed {
		result = s.criticalPathLocked(g, id)
	}
	s.mu.Unlock()
	if listed {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
		return
	}

	i, err := s.gh.Issue(r.Context(), n)
	switch {
	case github.IsNotFound(err):
		http.Error(w, fmt.Sprintf("#%d does not exist in %s", n, s.gh.Repo), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadGateway)
	case i.PullRequest != nil:
		http.Error(w, fmt.Sprintf("#%d is a pull request", n), http.StatusConflict)
	case i.State != "open":
		http.Error(w, fmt.Sprintf("#%d is closed", n), http.StatusConflict)
	default:
		http.Error(w, fmt.Sprintf("#%d is newer than the last poll. Run kindling resync", n), http.StatusConflict)
	}
}
