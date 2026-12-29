package experiment

import (
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"slices"
	"testing"
)

var preflightSeed = sha256.Sum256([]byte("delivery fixture preflight"))

func generate(t *testing.T, chain Chain, seed [32]byte) []Suite {
	t.Helper()
	suites, err := Generate(chain, seed)
	if err != nil {
		t.Fatal(err)
	}
	return suites
}

func TestGenerateReplaysAndRetainsCases(t *testing.T) {
	// Reject a generator that draws from runtime entropy, ignores the seed, or
	// drops or rewrites an earlier case as the requirements accumulate.
	for _, tc := range []struct {
		chain        Chain
		replacements int
	}{
		{Transfer, 3},
		{Reservations, 6},
	} {
		chain := tc.chain
		t.Run(string(chain), func(t *testing.T) {
			first := generate(t, chain, preflightSeed)
			second := generate(t, chain, preflightSeed)
			other := generate(t, chain, sha256.Sum256([]byte("other preflight")))
			if len(first) != int(Probe3) {
				t.Fatalf("generated %d steps", len(first))
			}
			for i, suite := range first {
				if suite.Digest() != second[i].Digest() || suite.Digest() == other[i].Digest() {
					t.Fatalf("digest does not reproducibly depend on the seed at step %d", suite.Step)
				}
				if _, err := Brief(chain, suite.Step); err != nil {
					t.Fatal(err)
				}
				if suite.Step == Probe1 {
					if len(suite.Retirements) != tc.replacements || len(suite.Replacements) != tc.replacements {
						t.Fatalf("probe 1 changes = %+v, %+v", suite.Retirements, suite.Replacements)
					}
				} else if len(suite.Retirements) != 0 || len(suite.Replacements) != 0 {
					t.Fatalf("unexpected changes at step %d", suite.Step)
				}
				if i > 0 {
					checkRetained(t, first[i-1], suite)
				}
			}
		})
	}
}

func TestGeneratedSuitesCoverCommandErrors(t *testing.T) {
	// Reject suites that cover only one of several commands with the same
	// contract or drop a required response after the introducing step.
	usageOnly := []Observation{{Status: 2, Stdout: "usage\n"}}
	transitionErrors := []Observation{
		{Status: 2, Stdout: "usage\n"},
		{Status: 1, Stdout: "missing\n"},
		{Status: 1, Stdout: "state\n"},
	}
	suites := map[Chain][]Suite{
		Transfer:     generate(t, Transfer, preflightSeed),
		Reservations: generate(t, Reservations, preflightSeed),
	}
	for _, tc := range []struct {
		chain     Chain
		step      Step
		command   string
		responses []Observation
	}{
		{Transfer, Build1, "submit", usageOnly},
		{Transfer, Build2, "fail", transitionErrors},
		{Transfer, Build2, "retry", transitionErrors},
		{Transfer, Build2, "resume", transitionErrors},
		{Transfer, Probe2, "dry-run", usageOnly},
		{Transfer, Probe3, "interrupt-retry", transitionErrors},
		{Reservations, Build1, "book", usageOnly},
		{Reservations, Build2, "wait", usageOnly},
		{Reservations, Build2, "promote", transitionErrors},
		{Reservations, Build2, "restore", transitionErrors},
		{Reservations, Probe2, "available", usageOnly},
		{Reservations, Probe3, "interrupt", transitionErrors},
	} {
		t.Run(string(tc.chain)+"/"+tc.command, func(t *testing.T) {
			for _, suite := range suites[tc.chain][tc.step-1:] {
				seen := make(map[Observation]bool)
				for _, c := range suite.cases {
					for _, invocation := range c.Calls {
						if len(invocation.Args) > 0 && invocation.Args[0] == tc.command {
							seen[invocation.Want] = true
						}
					}
				}
				for _, want := range tc.responses {
					if !seen[want] {
						t.Errorf("%s has no %s call expecting %+v", suite.Step.slug(), tc.command, want)
					}
				}
			}
		})
	}
}

func checkRetained(t *testing.T, previous, current Suite) {
	t.Helper()
	active := make(map[string]scenario, len(current.cases))
	for _, c := range current.cases {
		active[c.ID] = c
	}
	for _, c := range previous.cases {
		got, exists := active[c.ID]
		if slices.Contains(current.Retirements, c.ID) {
			if exists {
				t.Errorf("step %d still runs retired case %s", current.Step, c.ID)
			}
		} else if !exists || !reflect.DeepEqual(got, c) {
			t.Errorf("step %d changed retained case %s", current.Step, c.ID)
		}
	}
	for _, replacement := range current.Replacements {
		if _, exists := active[replacement.New]; !exists {
			t.Errorf("step %d is missing replacement %s", current.Step, replacement.New)
		}
	}
}

type stubSandbox struct {
	invoke func([]string) (Observation, error)
	close  func() error
}

func (s stubSandbox) Invoke(_ context.Context, args []string) (Observation, error) {
	return s.invoke(args)
}

func (s stubSandbox) Close() error {
	return s.close()
}

func TestScoreObservesExitOutputAndIsolatesCases(t *testing.T) {
	// Reject a scorer that compares only stdout, stops before public queries,
	// or starts another case without closing the previous sandbox.
	suite := Suite{cases: []scenario{
		{ID: "status", Calls: []call{ok("ok", "one")}},
		{ID: "stderr", Calls: []call{ok("ok", "two")}},
		{ID: "query", Calls: []call{ok("ok", "three"), ok("missing", "status")}},
	}}
	got := []Observation{
		{Status: 1, Stdout: "ok\n"},
		{Stdout: "ok\n", Stderr: "diagnostic"},
		{Stdout: "ok\n"},
		{Stdout: "pending\n"},
	}
	var calls, opened, closed int
	digest := suite.Digest()
	outcomes, err := Score(t.Context(), suite, func(context.Context) (Sandbox, error) {
		if opened != closed {
			t.Fatal("previous sandbox still open")
		}
		opened++
		return stubSandbox{
			invoke: func(args []string) (Observation, error) {
				defer func() { calls++ }()
				args[0] = "modified by invoker"
				return got[calls], nil
			},
			close: func() error {
				closed++
				return nil
			},
		}, nil
	})
	if err != nil || len(outcomes) != 3 || opened != 3 || closed != 3 || calls != 4 {
		t.Fatalf("outcomes=%+v, opened=%d, closed=%d, calls=%d, err=%v", outcomes, opened, closed, calls, err)
	}
	for i, invocation := range []int{1, 1, 2} {
		if m := outcomes[i].Mismatch; m == nil || m.Invocation != invocation {
			t.Errorf("case %s mismatch = %+v", outcomes[i].ID, m)
		}
	}
	if suite.Digest() != digest {
		t.Error("invoking a sandbox changed the suite")
	}
}

func TestScoreRejectsInfrastructureFailure(t *testing.T) {
	// Reject a scorer that reports infrastructure errors as candidate failures
	// or leaks the failing sandbox.
	suite := Suite{cases: []scenario{{ID: "exit", Calls: []call{ok("ok", "invoke")}}}}
	invokeErr := errors.New("cannot launch")
	closeErr := errors.New("cannot clean up")
	outcomes, err := Score(t.Context(), suite, func(context.Context) (Sandbox, error) {
		return stubSandbox{
			invoke: func([]string) (Observation, error) { return Observation{}, invokeErr },
			close:  func() error { return closeErr },
		}, nil
	})
	if outcomes != nil || !errors.Is(err, invokeErr) || !errors.Is(err, closeErr) {
		t.Fatalf("outcomes=%+v, err=%v", outcomes, err)
	}
}
