package backlog

import (
	"cmp"
	"slices"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Graph is what each issue of a poll waits on. It is immutable. Edges and issues use IDs because
// an external blocker can share a number with an issue in the open listing.
type Graph struct {
	listed map[int]int64
	nodes  map[int64]github.Issue
	edges  map[int64][]int64
}

// NewGraph returns the graph of the listed issues, their local edges by number
// and their blockers.
func NewGraph(list []github.Issue, localEdges map[int][]int, blockersOf map[int][]github.Issue) *Graph {
	g := &Graph{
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

// Node is one issue of a chain. An unlisted one is a blocker that the poll's
// listing did not hold.
type Node struct {
	Issue  github.Issue
	Listed bool
}

// ID returns the ID of the listed issue numbered n.
func (g *Graph) ID(n int) (int64, bool) {
	id, listed := g.listed[n]
	return id, listed
}

// Chain returns the longest chain of work that ends at the issue, in the order
// it can start, or the cycles it reaches.
func (g *Graph) Chain(target int64) ([]Node, []Cycle) {
	chain, cycles := issues.LongestChain(target, g.edges)
	var rendered []Cycle
	for _, cycle := range cycles {
		rendered = append(rendered, renderCycle(cycle, g.nodes, "waits for"))
	}
	var nodes []Node
	for _, id := range chain {
		i := g.nodes[id]
		listedID, found := g.listed[i.Number]
		nodes = append(nodes, Node{Issue: i, Listed: found && listedID == id})
	}
	return nodes, rendered
}
