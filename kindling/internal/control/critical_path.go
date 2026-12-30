package control

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// CriticalPath reports the issues in work order, or the cycles they reach.
type CriticalPath struct {
	Path   []IssueState    `json:"path"`
	Cycles []backlog.Cycle `json:"cycles"`
}

// criticalPathLocked resolves a listed target against the current graph and
// status rows. The caller holds mu.
func (s *Kindling) criticalPathLocked(g *backlog.Graph, target int64) CriticalPath {
	chain, cycles := g.Chain(target)
	result := CriticalPath{Cycles: cycles}
	for _, node := range chain {
		i, listed := node.Issue, node.Listed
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
			row.Reason = "not worked: " + why.Reason()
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
	id, listed := g.ID(n)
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

// publishedWaits returns the last complete wait graph. It is immutable, so a
// reader needs no lock.
func (s *Kindling) publishedWaits() *backlog.Graph {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitGraph
}
