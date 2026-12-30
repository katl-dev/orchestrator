package control

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Set by the Kindling package. The store reference keeps the tree file with
// the binary.
var sourceTreeFile string

const noBuildIdentity = "build carries no identity; the rebuild rule is off"

func readBuildIdentity() (commit, tree string) {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value, ""
			}
		}
	}
	if sourceTreeFile != "" {
		if data, err := os.ReadFile(sourceTreeFile); err == nil {
			return "", strings.TrimSpace(string(data))
		}
	}
	return "", ""
}

// syncBuild gives both rebuild checks a commit in the refreshed mirror.
func (s *Kindling) syncBuild(ctx context.Context) (string, error) {
	s.buildMu.Lock()
	hasIdentity := s.built != "" || s.builtTree != ""
	s.buildMu.Unlock()
	if !hasIdentity {
		s.setBuildWarning(noBuildIdentity)
		return "", nil
	}
	if err := s.ws.Sync(ctx); err != nil {
		return "", err
	}
	return s.resolveBuild(ctx)
}

// resolveBuild uses the default branch's first-parent history to identify the
// packaged tree. A later fetch can bring in a commit whose tree matches.
func (s *Kindling) resolveBuild(ctx context.Context) (string, error) {
	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	if s.built == "" {
		ref := s.defaultRef()
		commit, err := s.ws.CommitWithTree(ctx, ref, s.builtTree)
		if err != nil {
			return "", err
		}
		if commit == "" {
			s.setBuildWarning(fmt.Sprintf("build tree %s matches no commit on %s; the rebuild rule is off", issue.ShortSHA(s.builtTree), ref))
			return "", nil
		}
		s.built = commit
	} else if !s.ws.HasCommit(ctx, s.built) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		s.setBuildWarning(fmt.Sprintf("mirror lacks the build commit %s; the rebuild rule is off", issue.ShortSHA(s.built)))
		return "", nil
	}
	s.setBuildWarning("")
	return s.built, nil
}

func (s *Kindling) setBuildWarning(warning string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.config().Self.Sources) == 0 || warning == s.buildWarning {
		return
	}
	s.buildWarning = warning
	if warning != "" {
		s.behind = ""
		s.log.Warn(warning)
	}
}
