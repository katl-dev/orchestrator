package github

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

type settingsFixture struct {
	*Settings
	runnerAPI                     *fakeAPI
	rulesets                      []map[string]any
	immutableStatus, runnerStatus int
	immutableOn                   bool
	runnerLookups                 int
}

func newSettingsFixture(t *testing.T) *settingsFixture {
	t.Helper()
	repo := fakeGitHub(t, false, nil)
	runner := fakeGitHub(t, false, nil)
	runner.issuer = "Iv23testclient"
	tokens, err := NewRunnerTokens(runner.baseURL, "o/r", runner.issuer, runner.privateKey)
	if err != nil {
		t.Fatal(err)
	}
	tokens.auth.now = func() time.Time { return runner.now }
	f := &settingsFixture{
		Settings:        NewSettings(repo.Client, tokens),
		runnerAPI:       runner,
		immutableOn:     true,
		immutableStatus: http.StatusOK,
		runnerStatus:    http.StatusOK,
	}
	runner.rest = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/app" {
			t.Errorf("runner request = %s %s, want GET /app", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		verifyJWT(t, r, &runner.auth.key.PublicKey, runner.now, runner.issuer)
		f.runnerLookups++
		if f.runnerStatus != http.StatusOK {
			if f.runnerStatus == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			w.WriteHeader(f.runnerStatus)
			return
		}
		reply(t, w, map[string]int{"id": 73})
	}
	repo.rest = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer token-1" {
			t.Errorf("repository settings request = %s %s, want a GET signed by the orchestrator installation", r.Method, r.URL)
		}
		query := r.URL.Query()
		switch {
		case r.URL.Path == "/repos/o/r/rulesets":
			page, err := strconv.Atoi(query.Get("page"))
			if query.Get("includes_parents") != "true" || query.Get("per_page") != "100" || err != nil || page < 1 {
				t.Errorf("ruleset list query = %s, want includes_parents=true, per_page=100 and a page number", r.URL.RawQuery)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			entries := make([]map[string]int, 0)
			for index := (page - 1) * 100; index < min(page*100, len(f.rulesets)); index++ {
				entries = append(entries, map[string]int{"id": index + 1})
			}
			reply(t, w, entries)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/rulesets/"):
			id, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/repos/o/r/rulesets/"))
			if query.Get("includes_parents") != "true" || err != nil || id < 1 || id > len(f.rulesets) {
				t.Errorf("unexpected ruleset detail URL %s", r.URL)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			reply(t, w, f.rulesets[id-1])
		case r.URL.Path == "/repos/o/r/immutable-releases":
			w.WriteHeader(f.immutableStatus)
			reply(t, w, map[string]bool{"enabled": f.immutableOn})
		default:
			t.Errorf("unexpected repository settings path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
	return f
}

func confinementRuleset(name, target string) map[string]any {
	return map[string]any{
		"name":        name,
		"target":      target,
		"enforcement": "active",
		"conditions":  map[string]any{"ref_name": map[string]any{"include": []string{"~ALL"}, "exclude": []string{}}},
		"rules":       []map[string]string{{"type": "creation"}, {"type": "update"}, {"type": "deletion"}},
		"bypass_actors": []map[string]any{
			{"actor_type": "Integration", "actor_id": 42}, // The orchestrator App.
			{"actor_type": "Team", "actor_id": 73},        // A different actor type with the same ID.
		},
	}
}

func TestSettingsCheck(t *testing.T) {
	f := newSettingsFixture(t)
	const branch = "Org branches"
	for _, test := range []struct {
		name         string
		changeBranch func(map[string]any)
		missing      bool
		want         SettingsGap
	}{
		{name: "parent and repository rulesets confine"},
		{
			name:    "missing branch ruleset",
			missing: true,
			want:    SettingsGap{"branch confinement", "missing ruleset to restrict branch creation, update and deletion"},
		},
		{
			name:         "evaluate enforcement",
			changeBranch: func(rule map[string]any) { rule["enforcement"] = "evaluate" },
			want:         SettingsGap{branch, "branch restrictions are inactive (evaluate enforcement)"},
		},
		{
			name:         "disabled enforcement",
			changeBranch: func(rule map[string]any) { rule["enforcement"] = "disabled" },
			want:         SettingsGap{branch, "branch restrictions are inactive (disabled enforcement)"},
		},
		{
			name: "excludes a ref",
			changeBranch: func(rule map[string]any) {
				rule["conditions"] = map[string]any{"ref_name": map[string]any{
					"include": []string{"~ALL"},
					"exclude": []string{"refs/heads/main"},
				}}
			},
			want: SettingsGap{branch, `excludes branch refs ["refs/heads/main"]`},
		},
		{
			name: "limited include",
			changeBranch: func(rule map[string]any) {
				rule["conditions"] = map[string]any{"ref_name": map[string]any{"include": []string{"~DEFAULT_BRANCH"}}}
			},
			want: SettingsGap{branch, "does not cover every branch ref"},
		},
		{
			name: "omits deletion",
			changeBranch: func(rule map[string]any) {
				rule["rules"] = []map[string]string{{"type": "creation"}, {"type": "update"}}
			},
			want: SettingsGap{branch, "leaves branch deletion unrestricted"},
		},
		{
			name: "bypasses by numeric App ID",
			changeBranch: func(rule map[string]any) {
				rule["bypass_actors"] = []map[string]any{
					{"actor_type": "Integration", "actor_id": 42},
					{"actor_type": "Integration", "actor_id": 73},
				}
			},
			want: SettingsGap{branch, "runner App can bypass branch restrictions"},
		},
		{
			name:         "redacted bypass list",
			changeBranch: func(rule map[string]any) { delete(rule, "bypass_actors") },
			want:         SettingsGap{branch, "bypass list cannot be read for branch refs"},
		},
		{name: "empty bypass list", changeBranch: func(rule map[string]any) { rule["bypass_actors"] = []any{} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.rulesets = []map[string]any{confinementRuleset("Tags", "tag")}
			if !test.missing {
				rule := confinementRuleset(branch, "branch")
				rule["source_type"] = "Organization"
				if test.changeBranch != nil {
					test.changeBranch(rule)
				}
				f.rulesets = append(f.rulesets, rule)
			}
			var want []SettingsGap
			if test.want.Setting != "" {
				want = []SettingsGap{test.want}
			}
			if err := f.Check(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := f.Gaps(); !slices.Equal(got, want) {
				t.Errorf("gaps = %+v, want %+v", got, want)
			}
		})
	}
	if f.runnerLookups != 1 {
		t.Errorf("runner App ID was read %d times, want one successful read cached", f.runnerLookups)
	}
}

// A confining ruleset on a later page still protects a branch when another
// ruleset covering it gives the runner App a bypass.
func TestSettingsCheckStacksRulesetsAcrossPages(t *testing.T) {
	f := newSettingsFixture(t)
	bypass := confinementRuleset("Runner bypass", "branch")
	bypass["bypass_actors"] = []map[string]any{{"actor_type": "Integration", "actor_id": 73}}
	f.rulesets = append(f.rulesets, bypass, confinementRuleset("Tags", "tag"))
	for len(f.rulesets) < 100 {
		f.rulesets = append(f.rulesets, map[string]any{"name": "Push rules", "target": "push"})
	}
	f.rulesets = append(f.rulesets, confinementRuleset("All branches", "branch"))
	if err := f.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gaps := f.Gaps(); len(gaps) != 0 {
		t.Errorf("gaps = %+v, want none", gaps)
	}
}

// An unchanged set reports once even if GitHub reorders the rulesets. A read
// failure must neither replace the set nor produce a new gap warning.
func TestSettingsReportsChangedGapsAndPreservesFailedReads(t *testing.T) {
	f := newSettingsFixture(t)
	a := confinementRuleset("A branches", "branch")
	a["enforcement"] = "evaluate"
	z := confinementRuleset("Z branches", "branch")
	delete(z, "bypass_actors")
	farther := confinementRuleset("Partial branches", "branch")
	delete(farther, "conditions")
	delete(farther, "rules")
	f.rulesets = []map[string]any{z, farther, confinementRuleset("Tags", "tag"), a}
	f.immutableStatus = http.StatusNotFound
	var changes [][]SettingsGap
	f.onChange = func(gaps []SettingsGap) { changes = append(changes, gaps) }
	var output bytes.Buffer
	log := slog.New(slog.NewTextHandler(&output, nil))
	f.report(t.Context(), log)
	slices.Reverse(f.rulesets)
	f.report(t.Context(), log)
	want := []SettingsGap{
		{"A branches", "branch restrictions are inactive (evaluate enforcement)"},
		{"Z branches", "bypass list cannot be read for branch refs"},
		{"immutable releases", "published release assets and tags can change"},
	}
	if len(changes) != 1 || !slices.Equal(changes[0], want) ||
		strings.Count(output.String(), `level=WARN msg="GitHub repository settings gap"`) != len(want) {
		t.Fatalf("changes = %+v, log = %s, want one report of %+v", changes, &output, want)
	}
	copyOfGaps := f.Gaps()
	copyOfGaps[0] = SettingsGap{}
	f.rulesets = []map[string]any{confinementRuleset("Branches", "branch"), confinementRuleset("Tags", "tag")}
	f.immutableStatus = http.StatusForbidden
	var refused *StatusError
	if err := f.Check(t.Context()); !errors.As(err, &refused) || refused.Status != http.StatusForbidden {
		t.Fatalf("check error = %v, want HTTP 403", err)
	}
	output.Reset()
	f.report(t.Context(), log)
	if len(changes) != 1 || !slices.Equal(f.Gaps(), want) ||
		!strings.Contains(output.String(), `level=WARN msg="read GitHub repository settings"`) ||
		strings.Contains(output.String(), `msg="GitHub repository settings gap"`) {
		t.Fatalf("failed read left gaps %+v, changes %+v and log %s", f.Gaps(), changes, &output)
	}
	f.immutableStatus = http.StatusOK
	output.Reset()
	f.report(t.Context(), log)
	if len(f.Gaps()) != 0 || len(changes) != 2 || len(changes[1]) != 0 ||
		!strings.Contains(output.String(), `level=INFO msg="GitHub repository settings gaps cleared"`) {
		t.Fatalf("successful read left gaps %+v, changes %+v and log %s", f.Gaps(), changes, &output)
	}
}

// A gap affecting every setting must leave the existing runner token path live.
func TestSettingsGapsAllowRunnerToken(t *testing.T) {
	f := newSettingsFixture(t)
	f.immutableOn = false
	if err := f.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gaps := f.Gaps(); len(gaps) != 3 {
		t.Fatalf("gaps = %+v, want missing branch and tag confinement and immutable releases off", gaps)
	}
	if token, _, err := f.runner.Token(t.Context()); err != nil || token != "token-1" {
		t.Fatalf("mint with settings gaps = (%q, %v), want token-1", token, err)
	}
}

// Startup reports the gap immediately, before the first resync tick.
func TestSettingsRunChecksAtStartup(t *testing.T) {
	f := newSettingsFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f.onChange = func([]SettingsGap) { cancel() }
	var output bytes.Buffer
	f.Run(ctx, slog.New(slog.NewTextHandler(&output, nil)))
	if ctx.Err() != context.Canceled || len(f.Gaps()) != 2 ||
		strings.Count(output.String(), `level=WARN msg="GitHub repository settings gap"`) != 2 {
		t.Fatalf("startup ended with %v, gaps %+v and log %s", ctx.Err(), f.Gaps(), &output)
	}
}

// A settings read rate limit must neither block a mint nor be cached as the
// runner App's ID. The next permitted read can still establish confinement.
func TestSettingsAppReadRateLimitAllowsRunnerToken(t *testing.T) {
	f := newSettingsFixture(t)
	f.runnerStatus = http.StatusTooManyRequests
	var limited *rateLimitError
	if err := f.Check(t.Context()); !errors.As(err, &limited) {
		t.Fatalf("check error = %v, want rate limit", err)
	}
	if token, _, err := f.runner.Token(t.Context()); err != nil || token != "token-1" {
		t.Fatalf("mint after App read failed = (%q, %v), want token-1", token, err)
	}
	f.runnerAPI.now = f.runnerAPI.now.Add(time.Minute)
	f.runnerStatus = http.StatusOK
	f.rulesets = []map[string]any{confinementRuleset("Branches", "branch"), confinementRuleset("Tags", "tag")}
	if err := f.Check(t.Context()); err != nil || f.runnerLookups != 2 || len(f.Gaps()) != 0 {
		t.Fatalf("check after rate limit = %v, lookups = %d, gaps = %+v", err, f.runnerLookups, f.Gaps())
	}
}
