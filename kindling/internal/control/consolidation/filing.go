package consolidation

import (
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Filing is what previewing a head's spread drafts found for filing them at
// merge.
type Filing struct {
	Merged   *issue.SpreadMerge // the squash evidence, for a merged head
	bindings []binding
	Unfiled  []string // surviving corrections that could not be filed
}

// Record stores Merged under pr and binds the answers covered by existing work
// or duplicate drafts to their standing issues among those filed for source. It
// returns the lines that report coverage. Merged must be set. Assignment by PR
// and correction key makes the recording safe to repeat.
func (f Filing) Record(doc *issue.Document, pr, source int) (coverage []string) {
	if doc.SpreadMerges == nil {
		doc.SpreadMerges = map[int]issue.SpreadMerge{}
	}
	merged := *f.Merged
	merged.Cohorts = doc.SpreadMerges[pr].Cohorts
	if len(f.bindings) == 0 {
		doc.SpreadMerges[pr] = merged
		return nil
	}
	if doc.Filed == nil {
		doc.Filed = map[int]map[string]int{}
	}
	if doc.Filed[source] == nil {
		doc.Filed[source] = map[string]int{}
	}
	if doc.SpreadPaths == nil {
		doc.SpreadPaths = map[int]map[string][]string{}
	}
	if doc.SpreadPaths[source] == nil {
		doc.SpreadPaths[source] = map[string][]string{}
	}
	for _, bound := range f.bindings {
		number := bound.Issue
		if bound.DuplicateKey != "" {
			number = doc.Filed[source][bound.DuplicateKey]
		}
		covered := number > 0
		if number == 0 {
			number = doc.Filed[source][bound.Key]
		}
		if number > 0 {
			doc.Filed[source][bound.Key] = number
			doc.SpreadPaths[source][bound.Key] = bound.Paths
			if merged.Cohorts == nil {
				merged.Cohorts = map[string][]spread.HeadIdentity{}
			}
			merged.Cohorts[bound.Key] = bound.Cohort
			if covered {
				coverage = append(coverage, fmt.Sprintf("- Spread correction %s is covered by #%d.", bound.Key, number))
			}
		}
	}
	doc.SpreadMerges[pr] = merged
	return coverage
}
