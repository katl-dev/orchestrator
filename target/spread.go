package target

import (
	"slices"

	"github.com/katl-dev/orchestrator/review/spread"
)

// SpreadPaths is the path configuration used by a pinned spread read.
type SpreadPaths struct {
	Code  []string
	Tests []string
	Docs  []string
}

func (cfg Config) SpreadPaths() SpreadPaths {
	return SpreadPaths{
		Code:  slices.Clone(cfg.Paths[string(spread.Code)]),
		Tests: slices.Clone(cfg.Paths[string(spread.Tests)]),
		Docs:  slices.Clone(cfg.Paths[string(spread.Docs)]),
	}
}

func (p SpreadPaths) Enabled() bool {
	return len(p.Code)+len(p.Tests)+len(p.Docs) != 0
}

func (p SpreadPaths) Classify(name string) spread.Class {
	return spread.Classify(MatchPath(p.Code, name), MatchPath(p.Tests, name), MatchPath(p.Docs, name))
}

func (p SpreadPaths) Validate() error {
	for _, group := range []struct {
		class spread.Class
		globs []string
	}{{spread.Code, p.Code}, {spread.Tests, p.Tests}, {spread.Docs, p.Docs}} {
		if err := ValidateGlobs("paths."+string(group.class), group.globs); err != nil {
			return err
		}
	}
	return nil
}
