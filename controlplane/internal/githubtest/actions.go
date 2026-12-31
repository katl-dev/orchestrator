package githubtest

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
)

// PostedDispatch records the request sent to the workflow endpoint.
type PostedDispatch struct {
	Workflow         string
	Ref              string            `json:"ref"`
	Inputs           map[string]string `json:"inputs"`
	ReturnRunDetails bool              `json:"return_run_details"`
}

func (g *Server) actions(w http.ResponseWriter, r *http.Request, action string) {
	parts := strings.Split(action, "/")
	switch {
	case r.Method == http.MethodPost && len(parts) == 3 && parts[0] == "workflows" && parts[2] == "dispatches":
		g.dispatch(w, r, parts[1])
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "workflows" && parts[2] == "runs":
		g.RunLookups = append(g.RunLookups, r.URL.RequestURI())
		// Return all runs, independent of the query or workflow path.
		actionsPage(g, w, r, "workflow_runs", g.WorkflowRuns)
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "runs":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		g.RunReads = append(g.RunReads, id)
		for _, run := range g.WorkflowRuns {
			if run.ID == id {
				g.reply(w, run)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "runs" && parts[2] == "jobs":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		g.JobReads = append(g.JobReads, id)
		if g.FailNextJobs {
			g.FailNextJobs = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		actionsPage(g, w, r, "jobs", g.WorkflowJobs[id])
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "runs" && parts[2] == "artifacts":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		actionsPage(g, w, r, "artifacts", g.WorkflowArtifacts[id])
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "artifacts" && parts[2] == "zip":
		http.Redirect(w, r, g.URL+"/fixture-download/artifact/"+parts[1], http.StatusFound)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "jobs" && parts[2] == "logs":
		http.Redirect(w, r, g.URL+"/fixture-download/log/"+parts[1], http.StatusFound)
	default:
		g.T.Errorf("unexpected Actions request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *Server) download(w http.ResponseWriter, r *http.Request, object string) {
	if r.Header.Get("Authorization") != "" {
		g.T.Error("download host received an Authorization header")
	}
	kind, number, _ := strings.Cut(object, "/")
	id, _ := strconv.ParseInt(number, 10, 64)
	switch kind {
	case "log":
		g.LogReads = append(g.LogReads, id)
		if log, ok := g.JobLogs[id]; ok {
			_, _ = w.Write([]byte(log))
			return
		}
	case "artifact":
		g.ArtifactReads = append(g.ArtifactReads, id)
		if data, ok := g.ArtifactArchives[id]; ok {
			_, _ = w.Write(data)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

func (g *Server) dispatch(w http.ResponseWriter, r *http.Request, workflow string) {
	var dispatch PostedDispatch
	g.decode(r, &dispatch)
	dispatch.Workflow = workflow
	g.Dispatches = append(g.Dispatches, dispatch)
	g.wrote("dispatch")
	var outcome string
	if len(g.DispatchOutcomes) != 0 {
		outcome, g.DispatchOutcomes = g.DispatchOutcomes[0], g.DispatchOutcomes[1:]
	}
	if outcome == "missing" {
		w.WriteHeader(http.StatusGatewayTimeout)
		return
	}

	id := int64(100 + len(g.Dispatches))
	run := github.WorkflowRun{
		ID:         id,
		Path:       ".github/workflows/" + workflow,
		Event:      "workflow_dispatch",
		HeadBranch: dispatch.Ref,
		Status:     "queued",
		CreatedAt:  time.Now(),
	}
	run.TriggeringActor.ID = int64(g.AccountID)
	g.WorkflowRuns = append(g.WorkflowRuns, run)
	switch outcome {
	case "empty":
		w.WriteHeader(http.StatusNoContent)
	case "malformed":
		_, _ = w.Write([]byte("{"))
	default:
		g.reply(w, map[string]int64{"workflow_run_id": id})
	}
}

func actionsPage[T any](g *Server, w http.ResponseWriter, r *http.Request, field string, rows []T) {
	if rows == nil {
		rows = []T{}
	}
	query := r.URL.Query()
	start, _ := strconv.Atoi(query.Get("offset"))
	end := len(rows)
	if g.PageSize > 0 && start+g.PageSize < end {
		end = start + g.PageSize
		query.Set("offset", strconv.Itoa(end))
		w.Header().Set("Link", "<"+g.URL+r.URL.EscapedPath()+"?"+query.Encode()+">; rel=\"next\"")
	}
	g.reply(w, map[string][]T{field: rows[start:end]})
}
