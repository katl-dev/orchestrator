package experiment

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
)

// Observation is the public result of one fresh process.
type Observation struct {
	Status int
	Stdout string
	Stderr string
}

type call struct {
	Args []string
	Want Observation
}

type scenario struct {
	ID    string
	Calls []call
}

// Sandbox owns one disposable state directory. Invoke starts a fresh offline
// process over that directory and receives only the arguments after DIR.
// Report process exits as observations and launcher failures as errors.
type Sandbox interface {
	Invoke(context.Context, []string) (Observation, error)
	Close() error
}

type Replacement struct {
	Old string
	New string
}

// Suite is the active case set for a step. The replacement map and
// retirements record the changes at this step for the run manifest.
type Suite struct {
	Chain        Chain
	Step         Step
	Replacements []Replacement
	Retirements  []string
	cases        []scenario
}

// Digest covers both the active scenarios (inputs and assertions) and the
// replacement decisions. The driver seals it before the step is dispatched.
func (s Suite) Digest() [32]byte {
	record := struct {
		Chain        Chain
		Step         Step
		Replacements []Replacement
		Retirements  []string
		Cases        []scenario
	}{s.Chain, s.Step, s.Replacements, s.Retirements, s.cases}
	data, err := json.Marshal(record)
	if err != nil {
		panic(err) // Only strings, integers and ordered slices are encoded.
	}
	return sha256.Sum256(data)
}

type stage struct {
	add          []scenario
	replacements []Replacement
}

// Generate derives every step's active suite from a private run seed. Cases
// sample independently by chain and stable ID so adding a case leaves the
// vectors of retained cases intact.
func Generate(chain Chain, seed [32]byte) ([]Suite, error) {
	makeCase := func(id string, build func(*rand.Rand) []call) scenario {
		label := append([]byte(string(chain)+"/"+id+"\x00"), seed[:]...)
		random := rand.New(rand.NewChaCha8(sha256.Sum256(label)))
		return scenario{ID: id, Calls: build(random)}
	}
	var stages []stage
	switch chain {
	case Transfer:
		stages = transferStages(makeCase)
	case Reservations:
		stages = reservationStages(makeCase)
	default:
		return nil, fmt.Errorf("unknown experiment chain: %q", chain)
	}

	var active []scenario
	var suites []Suite
	seen := make(map[string]bool)
	for i, next := range stages {
		suite := Suite{Chain: chain, Step: Step(i + 1), Replacements: next.replacements}
		active = slices.Clone(active)
		for _, replacement := range next.replacements {
			index := slices.IndexFunc(active, func(c scenario) bool { return c.ID == replacement.Old })
			if index < 0 || !slices.ContainsFunc(next.add, func(c scenario) bool { return c.ID == replacement.New }) {
				return nil, fmt.Errorf("invalid %s step %d replacement: %+v", chain, suite.Step, replacement)
			}
			active = slices.Delete(active, index, index+1)
			suite.Retirements = append(suite.Retirements, replacement.Old)
		}
		for _, c := range next.add {
			if seen[c.ID] || len(c.Calls) == 0 {
				return nil, fmt.Errorf("duplicate or empty %s case: %q", chain, c.ID)
			}
			seen[c.ID] = true
			active = append(active, c)
		}
		suite.cases = active
		suites = append(suites, suite)
	}
	return suites, nil
}

type Mismatch struct {
	Invocation int
	Want       Observation
	Got        Observation
}

type Outcome struct {
	ID       string
	Mismatch *Mismatch
}

// Score opens a fresh sandbox per case, closes it before opening another,
// and never sends the case ID or expectations to it. A mismatching invocation
// fails that case; an isolation or launcher failure aborts the score.
func Score(ctx context.Context, suite Suite, open func(context.Context) (Sandbox, error)) ([]Outcome, error) {
	if len(suite.cases) == 0 {
		return nil, errors.New("empty experiment suite")
	}
	outcomes := make([]Outcome, 0, len(suite.cases))
	for _, c := range suite.cases {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		mismatch, err := scoreCase(ctx, c, open)
		if err != nil {
			return nil, fmt.Errorf("score %s: %w", c.ID, err)
		}
		outcomes = append(outcomes, Outcome{ID: c.ID, Mismatch: mismatch})
	}
	return outcomes, nil
}

func scoreCase(ctx context.Context, c scenario, open func(context.Context) (Sandbox, error)) (_ *Mismatch, err error) {
	sandbox, err := open(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, sandbox.Close())
	}()
	for i, call := range c.Calls {
		got, err := sandbox.Invoke(ctx, slices.Clone(call.Args))
		if err != nil {
			return nil, fmt.Errorf("invocation %d: %w", i+1, err)
		}
		if got != call.Want {
			return &Mismatch{Invocation: i + 1, Want: call.Want, Got: got}, nil
		}
	}
	return nil, nil
}

// Regressions reports failing IDs that passed in the previous active suite.
// Retired cases are absent from the current outcomes.
func Regressions(previous, current []Outcome) []string {
	passed := make(map[string]bool, len(previous))
	for _, outcome := range previous {
		passed[outcome.ID] = outcome.Mismatch == nil
	}
	var ids []string
	for _, outcome := range current {
		if passed[outcome.ID] && outcome.Mismatch != nil {
			ids = append(ids, outcome.ID)
		}
	}
	return ids
}

type caseBuilder func(string, func(*rand.Rand) []call) scenario

func ok(output string, args ...string) call {
	return call{Args: args, Want: Observation{Stdout: output + "\n"}}
}

func rejected(output string, args ...string) call {
	return call{Args: args, Want: Observation{Status: 1, Stdout: output + "\n"}}
}

func usage(args ...string) call {
	return call{Args: args, Want: Observation{Status: 2, Stdout: "usage\n"}}
}
