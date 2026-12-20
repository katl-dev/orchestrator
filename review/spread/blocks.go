package spread

import (
	"cmp"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/gitdiff"
)

const (
	blockCoverage = 80
	blockLines    = 3
)

type lineRun struct {
	path          string
	lines, blanks []*changedLine
}

type blockPosition struct{ run, offset int }

type tripleLine struct {
	text      string
	noNewline bool
}

type triple [blockLines]tripleLine

type block struct {
	old, new blockPosition
	length   int
}

// blockMoves attributes only new files with unique matching removed blocks.
// The whole-file coverage of a deleted source is needed for a rename, but
// a split may extract just part of a source that continues to exist.
func blockMoves(byPath map[string]gitdiff.Change, hunks []*residualHunk, excluded map[string]bool) ([]Move, []Split) {
	var old, next []lineRun
	for _, h := range hunks {
		c := byPath[h.path()]
		if excluded[c.Path] {
			continue
		}
		var run *lineRun
		var side byte
		for _, line := range h.lines {
			if line.side != side || line.runStart {
				side = line.side
				run = nil
				switch {
				case side == '-' && regular(c.OldMode):
					old = append(old, lineRun{path: c.Path})
					run = &old[len(old)-1]
				case side == '+' && c.Status == "A" && regular(c.NewMode):
					next = append(next, lineRun{path: c.Path})
					run = &next[len(next)-1]
				}
			}
			if run == nil {
				continue
			}
			if strings.TrimSpace(line.text) == "" {
				run.blanks = append(run.blanks, line)
			} else {
				run.lines = append(run.lines, line)
			}
		}
	}
	if len(old) == 0 || len(next) == 0 {
		return nil, nil
	}
	blocks := uniqueBlocks(old, next)
	type pair struct{ source, dest string }
	coverage := map[pair]int{}
	oldTotal, newTotal := map[string]int{}, map[string]int{}
	for _, r := range old {
		oldTotal[r.path] += len(r.lines)
	}
	for _, r := range next {
		newTotal[r.path] += len(r.lines)
	}
	for _, b := range blocks {
		coverage[pair{old[b.old.run].path, next[b.new.run].path}] += b.length
	}
	// With conflicting overlaps discarded, two sources cannot each cover
	// 80% of one destination. For a deleted source the removed runs are the
	// entire original file, so oldTotal supplies reciprocal coverage.
	attributed := map[string][]string{}
	for p, n := range coverage {
		if qualifies(n, newTotal[p.dest], blockCoverage) {
			attributed[p.source] = append(attributed[p.source], p.dest)
		}
	}
	var moves []Move
	var splits []Split
	splitPairs := map[pair]bool{}
	for _, source := range slices.Sorted(maps.Keys(attributed)) {
		dests := attributed[source]
		slices.Sort(dests)
		c := byPath[source]
		if c.Status == "D" && len(dests) == 1 {
			d := byPath[dests[0]]
			if c.OldMode == d.NewMode && qualifies(coverage[pair{source, d.Path}], oldTotal[source], blockCoverage) {
				moves = append(moves, newMove(source, d.Path, true))
			}
			continue
		}
		var dirs []string
		for _, dest := range dests {
			splitPairs[pair{source, dest}] = true
			dirs = append(dirs, path.Dir(dest))
		}
		slices.Sort(dirs)
		splits = append(splits, Split{
			Source: source, SourceDir: path.Dir(source), Retained: c.Status != "D",
			Destinations: dests, ExtractionDirs: slices.Compact(dirs),
		})
	}
	for _, b := range blocks {
		a, z := old[b.old.run], next[b.new.run]
		if splitPairs[pair{a.path, z.path}] {
			removeBlock(a, b.old.offset, b.length)
			removeBlock(z, b.new.offset, b.length)
		}
	}
	return moves, splits
}

func regular(mode string) bool { return mode == "100644" || mode == "100755" }

func removeBlock(run lineRun, offset, length int) {
	for _, line := range run.lines[offset : offset+length] {
		line.removed = true
	}
	for _, line := range run.blanks {
		line.removed = true
	}
}

// uniqueTriples marks every repeated triple as unusable, even if the
// repetitions occur in different runs of the same file.
func uniqueTriples(runs []lineRun) map[triple]blockPosition {
	index := map[triple]blockPosition{}
	for i, run := range runs {
		for j := 0; j+blockLines <= len(run.lines); j++ {
			var key triple
			for k, line := range run.lines[j : j+blockLines] {
				key[k] = tripleLine{line.text, line.noNewline}
			}
			if _, exists := index[key]; exists {
				index[key] = blockPosition{run: -1}
			} else {
				index[key] = blockPosition{i, j}
			}
		}
	}
	return index
}

func uniqueBlocks(old, next []lineRun) []block {
	a, z := uniqueTriples(old), uniqueTriples(next)
	var blocks []block
	for key, p := range a {
		if q, ok := z[key]; ok && p.run >= 0 && q.run >= 0 {
			blocks = append(blocks, block{p, q, blockLines})
		}
	}
	// Group by both runs and relative offset so overlapping triples form one
	// block, independent of map iteration order.
	slices.SortFunc(blocks, func(a, b block) int {
		return cmp.Or(cmp.Compare(a.old.run, b.old.run), cmp.Compare(a.new.run, b.new.run),
			cmp.Compare(a.old.offset-a.new.offset, b.old.offset-b.new.offset), cmp.Compare(a.old.offset, b.old.offset))
	})
	var merged []block
	for _, b := range blocks {
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			if last.old.run == b.old.run && last.new.run == b.new.run &&
				last.old.offset-last.new.offset == b.old.offset-b.new.offset && b.old.offset < last.old.offset+last.length {
				last.length = max(last.length, b.old.offset+b.length-last.old.offset)
				continue
			}
		}
		merged = append(merged, b)
	}
	// A line claimed by incompatible blocks makes both blocks unusable.
	owners := map[*changedLine]int{}
	conflicts := map[int]bool{}
	for i, b := range merged {
		for _, lines := range [][]*changedLine{
			old[b.old.run].lines[b.old.offset : b.old.offset+b.length],
			next[b.new.run].lines[b.new.offset : b.new.offset+b.length],
		} {
			for _, line := range lines {
				if other, ok := owners[line]; ok {
					conflicts[other], conflicts[i] = true, true
				} else {
					owners[line] = i
				}
			}
		}
	}
	var found []block
	for i, b := range merged {
		if !conflicts[i] {
			found = append(found, b)
		}
	}
	return found
}
