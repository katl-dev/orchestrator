package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const settingsInterval = 5 * time.Minute

// SettingsGap names a repository setting and what its configuration leaves open.
type SettingsGap struct{ Setting, Opens string }

// Settings keeps the last complete observation of the target's confinement.
type Settings struct {
	client *Client
	runner *RunnerTokens

	checkMu  sync.Mutex // Orders complete checks and their change signals.
	mu       sync.RWMutex
	gaps     []SettingsGap
	onChange func([]SettingsGap)
}

func NewSettings(client *Client, runner *RunnerTokens) *Settings {
	return &Settings{client: client, runner: runner}
}

// Gaps returns a copy of the last successfully read gap set.
func (s *Settings) Gaps() []SettingsGap {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.gaps)
}

// Check refreshes the gap set after a complete GitHub read.
func (s *Settings) Check(ctx context.Context) error {
	_, _, err := s.check(ctx)
	return err
}

func (s *Settings) check(ctx context.Context) ([]SettingsGap, bool, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	id, err := s.runner.AppID(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("read runner App ID: %w", err)
	}
	details, err := s.client.readRulesets(ctx)
	if err != nil {
		return nil, false, err
	}
	immutableOn, err := s.client.readImmutableReleases(ctx)
	if err != nil {
		return nil, false, err
	}
	gaps := settingsGaps(details, immutableOn, id)
	s.mu.Lock()
	changed := !slices.Equal(s.gaps, gaps)
	s.gaps = gaps
	s.mu.Unlock()
	if changed && s.onChange != nil {
		s.onChange(slices.Clone(gaps))
	}
	return gaps, changed, nil
}

// Run checks immediately and then every five minutes. Its in-memory gap
// set suppresses duplicate reports until the next process restart.
func (s *Settings) Run(ctx context.Context, log *slog.Logger) {
	ticker := time.NewTicker(settingsInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		s.report(ctx, log)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Settings) report(ctx context.Context, log *slog.Logger) {
	gaps, changed, err := s.check(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("read GitHub repository settings", "error", err)
		}
		return
	}
	if !changed {
		return
	}
	if len(gaps) == 0 {
		log.Info("GitHub repository settings gaps cleared")
	}
	for _, gap := range gaps {
		log.Warn("GitHub repository settings gap", "setting", gap.Setting, "opens", gap.Opens)
	}
}

type refRuleset struct {
	Name, Target, Enforcement string
	Conditions                struct {
		RefName struct {
			Include, Exclude []string
		} `json:"ref_name"`
	}
	Rules        []struct{ Type string }
	BypassActors *[]struct {
		ID   int64  `json:"actor_id"`
		Type string `json:"actor_type"`
	} `json:"bypass_actors"`
}

// Deliberate duplication: CheckRuns in checks.go also reads numbered REST
// pages until a short raw page. Keeping the loop here keeps the ruleset detail
// reads next to the listing. Share it when a third REST reader needs the same
// pagination contract.
func (c *Client) readRulesets(ctx context.Context) ([]refRuleset, error) {
	const pageSize = 100
	base := c.baseURL + "/repos/" + c.auth.repositoryPath + "/rulesets"
	var details []refRuleset
	for page := 1; ; page++ {
		var entries []struct{ ID int64 }
		path := fmt.Sprintf("%s?includes_parents=true&per_page=%d&page=%d", base, pageSize, page)
		if err := c.getJSON(ctx, path, &entries); err != nil {
			return nil, fmt.Errorf("list repository rulesets page %d: %w", page, err)
		}
		for _, entry := range entries {
			var detail refRuleset
			path := fmt.Sprintf("%s/%d?includes_parents=true", base, entry.ID)
			if err := c.getJSON(ctx, path, &detail); err != nil {
				return nil, fmt.Errorf("read repository ruleset %d: %w", entry.ID, err)
			}
			details = append(details, detail)
		}
		if len(entries) < pageSize {
			return details, nil
		}
	}
}

func (c *Client) readImmutableReleases(ctx context.Context) (bool, error) {
	var status struct{ Enabled bool }
	path := c.baseURL + "/repos/" + c.auth.repositoryPath + "/immutable-releases"
	if err := c.getJSON(ctx, path, &status); err != nil {
		var refused *StatusError
		if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
			return false, nil
		}
		return false, fmt.Errorf("read immutable releases: %w", err)
	}
	return status.Enabled, nil
}

func settingsGaps(details []refRuleset, immutableOn bool, runnerAppID int64) []SettingsGap {
	var gaps []SettingsGap
	for _, target := range []string{"branch", "tag"} {
		gaps = append(gaps, confinementGaps(details, target, runnerAppID)...)
	}
	if !immutableOn {
		gaps = append(gaps, SettingsGap{"immutable releases", "published release assets and tags can change"})
	}
	slices.SortFunc(gaps, func(a, b SettingsGap) int {
		return cmp.Or(cmp.Compare(a.Setting, b.Setting), cmp.Compare(a.Opens, b.Opens))
	})
	return gaps
}

func confinementGaps(details []refRuleset, target string, runnerAppID int64) []SettingsGap {
	var closest []SettingsGap
	var fewest int
	for _, rule := range details {
		if rule.Target != target {
			continue
		}
		problems := rule.confinementProblems(runnerAppID)
		if len(problems) == 0 {
			// Rulesets stack. One complete ruleset confines this target.
			return nil
		}
		if fewest == 0 || len(problems) < fewest {
			fewest = len(problems)
			closest = closest[:0]
		}
		if len(problems) == fewest {
			closest = append(closest, SettingsGap{rule.Name, strings.Join(problems, ", ")})
		}
	}
	if len(closest) == 0 {
		return []SettingsGap{{target + " confinement", "missing ruleset to restrict " + target + " creation, update and deletion"}}
	}
	return closest
}

func (r refRuleset) confinementProblems(runnerAppID int64) []string {
	var problems []string
	if r.Enforcement != "active" {
		problems = append(problems, fmt.Sprintf("%s restrictions are inactive (%s enforcement)", r.Target, r.Enforcement))
	}
	refs := r.Conditions.RefName
	if !slices.Contains(refs.Include, "~ALL") {
		problems = append(problems, "does not cover every "+r.Target+" ref")
	}
	if len(refs.Exclude) > 0 {
		excluded := slices.Clone(refs.Exclude)
		slices.Sort(excluded)
		problems = append(problems, fmt.Sprintf("excludes %s refs %q", r.Target, excluded))
	}
	for _, operation := range []string{"creation", "update", "deletion"} {
		if !slices.ContainsFunc(r.Rules, func(rule struct{ Type string }) bool { return rule.Type == operation }) {
			problems = append(problems, "leaves "+r.Target+" "+operation+" unrestricted")
		}
	}
	if r.BypassActors == nil {
		problems = append(problems, "bypass list cannot be read for "+r.Target+" refs")
	} else {
		for _, actor := range *r.BypassActors {
			if actor.Type == "Integration" && actor.ID == runnerAppID {
				problems = append(problems, "runner App can bypass "+r.Target+" restrictions")
				break
			}
		}
	}
	return problems
}
