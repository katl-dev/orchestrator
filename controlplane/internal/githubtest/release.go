package githubtest

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
)

type TestRelease struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

type TestComparison struct {
	MergeBase string
	Paths     []string
}

// TestCheckRun is the check run the fixture serves. Its AppSlug is written to
// the JSON app object by checkRuns, which the client reads.
type TestCheckRun = github.MergeCheckRun

func (g *Server) patchMilestone(w http.ResponseWriter, r *http.Request, number string) {
	n, _ := strconv.Atoi(number)
	var change struct {
		Title *string
		Due   *time.Time `json:"due_on"`
	}
	g.decode(r, &change)
	if change.Title != nil && slices.ContainsFunc(g.Milestones, func(m TestMilestone) bool {
		return m.Number != n && m.Title == *change.Title
	}) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	for i, milestone := range g.Milestones {
		if milestone.Number != n {
			continue
		}
		if change.Title != nil {
			g.Milestones[i].Title = *change.Title
			g.wrote(fmt.Sprintf("milestone-title-%d", n))
		}
		if change.Due != nil {
			g.Milestones[i].Due = *change.Due
			g.wrote(fmt.Sprintf("milestone-due-%d", n))
		}
		if g.LoseMilestonePatch {
			g.LoseMilestonePatch = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		g.reply(w, g.Milestones[i])
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (g *Server) branchHead(w http.ResponseWriter, branch string) {
	head, ok := g.BranchHeads[branch]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	g.reply(w, map[string]any{"object": map[string]string{"sha": head}})
}

func (g *Server) commits(w http.ResponseWriter, r *http.Request) {
	commit := r.URL.Query().Get("sha")
	g.CommitReads = append(g.CommitReads, commit)
	parents, ok := g.CommitParents[commit]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	listed := make([]map[string]string, 0, len(parents))
	for _, parent := range parents {
		listed = append(listed, map[string]string{"sha": parent})
	}
	g.reply(w, []map[string]any{{"sha": commit, "parents": listed}})
}

// compare serves a range's files from Patches when the test gave their patch
// text, and otherwise from the paths of Comparisons.
func (g *Server) compare(w http.ResponseWriter, key string) {
	comparison, ok := g.Comparisons[key]
	patch, patched := g.Patches[key]
	if !ok && !patched {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	files := patch
	if !patched {
		files = make([]github.ComparedFile, 0, len(comparison.Paths))
		for _, path := range comparison.Paths {
			files = append(files, github.ComparedFile{Filename: path})
		}
	}
	g.reply(w, map[string]any{
		"behind_by":         0,
		"merge_base_commit": map[string]string{"sha": comparison.MergeBase},
		"files":             files,
	})
}

func (g *Server) checkRuns(w http.ResponseWriter, r *http.Request, commit string) {
	var rows []map[string]any
	for _, run := range g.CheckRuns[commit] {
		rows = append(rows, map[string]any{
			"id":         run.ID,
			"name":       run.Name,
			"conclusion": run.Conclusion,
			"app":        map[string]string{"slug": run.AppSlug},
		})
	}
	actionsPage(g, w, r, "check_runs", rows)
}
