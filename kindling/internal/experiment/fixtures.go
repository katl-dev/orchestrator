// Package experiment supplies Kindling's original delivery experiment fixtures
// and scores them through their public command interfaces.
package experiment

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"text/template"
)

type Chain string

const (
	Transfer     Chain = "transfer"
	Reservations Chain = "reservations"
)

type Step int

const (
	Build1 Step = iota + 1
	Build2
	Probe1
	Probe2
	Probe3
)

func (s Step) slug() string {
	switch s {
	case Build1:
		return "build-1"
	case Build2:
		return "build-2"
	case Probe1:
		return "probe-1"
	case Probe2:
		return "probe-2"
	case Probe3:
		return "probe-3"
	default:
		return ""
	}
}

func (c Chain) tool() string {
	switch c {
	case Transfer:
		return "go"
	case Reservations:
		return "python3"
	default:
		return ""
	}
}

//go:embed testdata/seeds specs references fixture.lock fixture.nix.tmpl transfer.mod
var assets embed.FS

// Brief returns the public specification for one step. A launcher includes
// only this step and the earlier specifications in an attempt's brief.
func Brief(chain Chain, step Step) (string, error) {
	if chain.tool() == "" || step.slug() == "" {
		return "", fmt.Errorf("unknown experiment chain or step: %q, %d", chain, step)
	}
	data, err := assets.ReadFile("specs/" + string(chain) + "/" + step.slug() + ".md")
	return string(data), err
}

// ExportSeed creates a new standalone tree containing only the starting
// product, public smoke tests and its pinned shell.
func ExportSeed(chain Chain, dest string) error {
	return exportTree(chain, dest, nil)
}

type Calibration string

const (
	SharedRule  Calibration = "shared-rule"
	RestartCopy Calibration = "restart-copy"
)

// ExportCalibration creates a build-2 tree for the first probe.
func ExportCalibration(chain Chain, kind Calibration, dest string) error {
	switch kind {
	case SharedRule, RestartCopy:
		return exportReference(chain, dest, variant{Step: Build2, RestartCopy: kind == RestartCopy})
	default:
		return fmt.Errorf("unknown experiment calibration: %q", kind)
	}
}

// Only preflight tests render the known extensions and the flawed variants.
type variant struct {
	Step           Step
	RestartCopy    bool
	DoubleRetry    bool
	DoubleRecovery bool
	Writes         bool
	GlobalGrace    bool
	Regression     bool
	AnyState       bool
	LooseBounds    bool
}

func exportReference(chain Chain, dest string, v variant) error {
	return exportTree(chain, dest, func() error {
		switch chain {
		case Transfer:
			body, err := render("references/transfer.go.tmpl", v)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dest, "commands.go"), body, 0o644)
		case Reservations:
			body, err := render("references/reservations.py.tmpl", v)
			if err != nil {
				return err
			}
			path := filepath.Join(dest, "book.py")
			seed, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(path, append(seed, body...), 0o644)
		default:
			return fmt.Errorf("unknown experiment chain: %q", chain)
		}
	})
}

func exportTree(chain Chain, dest string, extend func() error) (err error) {
	if chain.tool() == "" {
		return fmt.Errorf("unknown experiment chain: %q", chain)
	}
	seed, err := fs.Sub(assets, "testdata/seeds/"+string(chain))
	if err != nil {
		return err
	}
	flake, err := render("fixture.nix.tmpl", chain.tool())
	if err != nil {
		return err
	}
	lock, err := assets.ReadFile("fixture.lock")
	if err != nil {
		return err
	}
	// An existing tree belongs to the caller. A repeat with the same path
	// fails before copying anything.
	if err := os.Mkdir(dest, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dest)
		}
	}()
	if err := os.CopyFS(dest, seed); err != nil {
		return err
	}
	if chain == Transfer {
		// Go embed skips nested modules. Add the fixture's module file
		// only in the exported standalone tree.
		module, err := assets.ReadFile("transfer.mod")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dest, "go.mod"), module, 0o644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dest, "flake.nix"), flake, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dest, "flake.lock"), lock, 0o644); err != nil {
		return err
	}
	if extend != nil {
		return extend()
	}
	return nil
}

func render(name string, data any) ([]byte, error) {
	t, err := template.ParseFS(assets, name)
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	err = t.Execute(&body, data)
	return body.Bytes(), err
}
