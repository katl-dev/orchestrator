package facts

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// WriteOpenBlockerChains shows what the blockers the drafts name wait on.
func (f *Facts) WriteOpenBlockerChains(b *brief.Brief, drafts []issue.Draft) {
	seen := map[int]bool{}
	var blockers []int
	for _, d := range drafts {
		for _, n := range d.BlockedBy {
			if !seen[n] {
				seen[n] = true
				blockers = append(blockers, n)
			}
		}
	}
	if len(blockers) == 0 {
		return
	}

	// The published graph is immutable, so the walk and rendering need no lock.
	g := f.Waits()

	b.Section("Open blocker chains")
	if g == nil {
		b.Text("No complete issue graph has been published. The review continues without chains.")
		return
	}
	b.Text("These chains come from the last complete poll. Each lists work in the order it can start and ends at the named blocker. A parent waits on its open sub-issues.")
	for _, n := range blockers {
		b.Subsection("Blocker #%d", n)
		id, listed := g.ID(n)
		if !listed {
			b.Text("This issue was absent from the last complete poll's list of open issues. It may be closed or may have opened since that poll, so no chain is shown.")
			continue
		}
		chain, cycles := g.Chain(id)
		if len(cycles) > 0 {
			b.Text("A dependency cycle prevents a chain from being shown.")
			var shown []string
			for _, cycle := range cycles {
				shown = append(shown, cycle.Text)
			}
			b.List(shown)
			continue
		}
		var lines []string
		for i, link := range chain {
			node := link.Issue
			repo := f.GitHub.RepositoryOf(node)
			if strings.EqualFold(repo, f.Repo()) {
				repo = ""
			}
			line := fmt.Sprintf("%d. %s#%d", i+1, repo, node.Number)
			if title, admitted := f.Render(node.User.Login, node.Title); admitted {
				line += " " + title
			} else {
				line += " (its text is not passed on)"
			}
			lines = append(lines, line)
		}
		b.Text("%s", strings.Join(lines, "\n"))
	}
}
