// Package standalone runs a bounded agent attempt without a control plane.
package standalone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/roles"
)

var errSpend = errors.New("attempt spend limit exceeded")

// Attempt is a resolved local invocation. Zero Spend or Runtime disables that limit.
type Attempt struct {
	Harness   agent.Harness
	Profile   agent.Profile
	ModelID   string
	Template  *roles.Template
	Context   roles.Context
	Brief     string
	Dir       string
	LaunchDir string
	Prices    map[string]agent.Price
	Spend     float64
	Runtime   time.Duration
	Stderr    io.Writer
}

// Report contains the final outcome and the combined usage of all turns.
type Report struct {
	End      agent.EndReason         `json:"end"`
	Result   json.RawMessage         `json:"result"`
	Problems []string                `json:"problems"`
	Turns    int                     `json:"turns"`
	Usage    map[string]agent.Tokens `json:"usage"`
	Cost     float64                 `json:"cost"`
}

// Run launches one attempt and, if the result can be repaired, one resumed turn.
func Run(ctx context.Context, a Attempt) (Report, error) {
	report := Report{End: agent.EndFailed, Problems: []string{}, Usage: make(map[string]agent.Tokens)}
	// This directory is shared by attempts of the same role.
	if err := os.MkdirAll(a.LaunchDir, 0o700); err != nil {
		return report, err
	}
	if a.Stderr == nil {
		a.Stderr = os.Stderr
	}
	tmpl := a.Template
	headLine, closeHead, err := openHeadLine(a.Dir)
	if err != nil {
		return report, err
	}
	defer func() { _ = closeHead() }()
	validation := a.Context
	validation.HeadLine = headLine
	spec := agent.Spec{
		Profile:      a.Profile,
		ModelID:      a.ModelID,
		LaunchDir:    a.LaunchDir,
		Instructions: tmpl.CommonBody + "\n\n" + tmpl.Body,
		Brief:        a.Brief,
		ResultSchema: tmpl.Schema(),
		Access:       tmpl.Access,
		Web:          tmpl.Web,
		Dirs:         []agent.Dir{{Path: a.Dir, Access: tmpl.Access}},
	}
	caps := a.Harness.Capabilities()
	for {
		report.Turns++
		turn := agent.NewUsageReport(caps, a.ModelID)
		var result json.RawMessage
		var end agent.Event
		err := a.runTurn(ctx, spec, func(e agent.Event) error {
			turn.Add(e)
			switch e.Kind {
			case agent.EventResult:
				result = bytes.Clone(e.Result)
			case agent.EventEnd:
				end = e
			case agent.EventUsage:
				if a.Spend > 0 && report.Cost+agent.Cost(a.Prices, turn.Tokens) > a.Spend {
					return errSpend
				}
			}
			return nil
		})
		for model, tokens := range turn.Tokens {
			report.Usage[model] = report.Usage[model].Add(tokens)
		}
		report.Cost = agent.Cost(a.Prices, report.Usage)

		switch {
		case errors.Is(err, errSpend):
			report.End = agent.EndLimit
			return report, nil
		case errors.Is(err, errRuntime):
			report.End = agent.EndTimeout
			return report, nil
		case err != nil:
			return report, err
		case end.End == agent.EndLimit || end.End == agent.EndTimeout || end.End == agent.EndFailed:
			report.End = end.End
			return report, nil
		case end.End == agent.EndUnavailable:
			return report, errors.New("harness finished without a result")
		case end.End != agent.EndDone:
			return report, errors.New("harness exited without an end event")
		case !agent.HasResult(result):
			return report, errors.New("harness finished without a result")
		}

		err = tmpl.Validate(result, validation)
		if err == nil {
			report.End, report.Result, report.Problems = agent.EndDone, result, []string{}
			return report, nil
		}
		var invalid *roles.Invalid
		if !errors.As(err, &invalid) {
			return report, err
		}
		report.Problems = strings.Split(invalid.Error(), "\n")
		if report.Turns == 2 || !caps.Resume || end.Resume == nil {
			return report, nil
		}
		spec.Resume, spec.Brief = end.Resume, invalid.RepairBrief()
	}
}

// Deliberate duplication: openHeadLine and runner/collect.go's checkoutHeadLine
// read lines with the same semantics, refusing non-regular files. Join these
// when standalone and the runner share an attempt context.
func openHeadLine(dir string) (func(string, int) (string, bool), func() error, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	return func(path string, n int) (string, bool) {
		file, err := root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
		if err != nil {
			return "", false
		}
		defer func() { _ = file.Close() }()
		if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
			return "", false
		}
		content, err := io.ReadAll(file)
		if err != nil {
			return "", false
		}
		for line := range strings.SplitAfterSeq(string(content), "\n") {
			n--
			if n == 0 && line != "" {
				return strings.TrimSuffix(line, "\n"), true
			}
		}
		return "", false
	}, root.Close, nil
}
