package target

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The purposes of a world brought up by journeys.up.
const (
	PurposeJourney = "journey"
	PurposeDevelop = "develop"
)

// The kinds of position journeys.up returns.
const (
	KindUser  = "user"
	KindWorld = "world"
	KindSetup = "setup"
)

// BuildInput identifies a build and the absolute directory for its artifacts.
type BuildInput struct {
	ID     string `json:"id"`
	Output string `json:"output"`
}

// ParseBuildOutput returns the existing local artifacts produced by journeys.build.
func ParseBuildOutput(data []byte, folder string) ([]string, error) {
	var wire struct {
		Artifacts []*string `json:"artifacts"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return nil, fmt.Errorf("journeys.build output: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("journeys.build output: unexpected data after the document")
	}
	if wire.Artifacts == nil {
		return nil, fmt.Errorf("journeys.build output: artifacts must be an array")
	}
	artifacts, err := unwrapStrings("artifacts", wire.Artifacts)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	for _, path := range artifacts {
		if !filepath.IsLocal(path) || filepath.Clean(path) == "." {
			return nil, fmt.Errorf("artifact %q must be a path inside the output folder", path)
		}
		if _, err := root.Stat(path); err != nil {
			return nil, fmt.Errorf("validate artifact %q: %w", path, err)
		}
	}
	return artifacts, nil
}

// UpInput is the document journeys.up reads: what to bring up and why.
type UpInput struct {
	ID        string   `json:"id"`
	StateDir  string   `json:"state_dir"`
	Purpose   string   `json:"purpose"`
	Artifacts []string `json:"artifacts"`
	Setup     UpSetup  `json:"setup"`
	Source    string   `json:"source,omitempty"`
}

// UpSetup is the setup a journey spec asks for.
type UpSetup struct {
	Nodes  int    `json:"nodes"`
	Config string `json:"config"`
}

// UpOutput is the document journeys.up returns: the whole allowlist of a world.
type UpOutput struct {
	Positions []Position `json:"positions"`
	Docs      []string   `json:"docs"`
}

// Position is one place in the world an agent's call can run through.
type Position struct {
	Name  string   `json:"name"`
	Kind  string   `json:"kind"`
	Exec  []string `json:"exec"`
	Tools []string `json:"tools"`
}

// Validate requires an absolute state directory and a source appropriate to
// the purpose. A development world names its worktree and a journey names none.
func (in UpInput) Validate() error {
	if !filepath.IsAbs(in.StateDir) {
		return fmt.Errorf("state_dir must be an absolute path")
	}
	switch in.Purpose {
	case PurposeJourney:
		if in.Source != "" {
			return fmt.Errorf("source is for purpose %q only", PurposeDevelop)
		}
	case PurposeDevelop:
		if !filepath.IsAbs(in.Source) {
			return fmt.Errorf("source must be an absolute path for purpose %q", PurposeDevelop)
		}
	default:
		return fmt.Errorf("purpose %q must be %q or %q", in.Purpose, PurposeJourney, PurposeDevelop)
	}
	return nil
}

// ParseUpOutput decodes and validates the document journeys.up prints.
func ParseUpOutput(data []byte) (UpOutput, error) {
	var wire upOutputWire
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return UpOutput{}, fmt.Errorf("journeys.up output: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return UpOutput{}, fmt.Errorf("journeys.up output: unexpected data after the document")
	}
	out, err := wire.convert()
	if err != nil {
		return UpOutput{}, fmt.Errorf("journeys.up output: %w", err)
	}
	if err := out.validate(); err != nil {
		return UpOutput{}, fmt.Errorf("journeys.up output: %w", err)
	}
	return out, nil
}

// The wire types decode strings as pointers so that a null element is told
// apart from an empty string, which the target may supply as an argument.
type upOutputWire struct {
	Positions []positionWire `json:"positions"`
	Docs      []*string      `json:"docs"`
}

type positionWire struct {
	Name  string    `json:"name"`
	Kind  string    `json:"kind"`
	Exec  []*string `json:"exec"`
	Tools []*string `json:"tools"`
}

func (wire upOutputWire) convert() (UpOutput, error) {
	// docs is part of the document: a producer that drops it is refused, and
	// an empty array says there are none.
	if wire.Docs == nil {
		return UpOutput{}, fmt.Errorf("docs must be an array")
	}
	var out UpOutput
	for i, p := range wire.Positions {
		key := fmt.Sprintf("positions[%d]", i)
		exec, err := unwrapStrings(key+".exec", p.Exec)
		if err != nil {
			return UpOutput{}, err
		}
		tools, err := unwrapStrings(key+".tools", p.Tools)
		if err != nil {
			return UpOutput{}, err
		}
		out.Positions = append(out.Positions, Position{Name: p.Name, Kind: p.Kind, Exec: exec, Tools: tools})
	}
	docs, err := unwrapStrings("docs", wire.Docs)
	if err != nil {
		return UpOutput{}, err
	}
	out.Docs = docs
	return out, nil
}

func unwrapStrings(key string, in []*string) ([]string, error) {
	var out []string
	for i, s := range in {
		if s == nil {
			return nil, fmt.Errorf("%s[%d] must be a string, not null", key, i)
		}
		out = append(out, *s)
	}
	return out, nil
}

func (out UpOutput) validate() error {
	seen := map[string]bool{}
	hasUser := false
	for i, p := range out.Positions {
		key := fmt.Sprintf("positions[%d]", i)
		switch {
		case p.Name == "":
			return fmt.Errorf("%s.name must not be empty", key)
		case strings.Contains(p.Name, "/"):
			return fmt.Errorf("%s.name %q must not contain \"/\"", key, p.Name)
		case p.Name == "open" || p.Name == "close":
			return fmt.Errorf("%s.name %q is reserved", key, p.Name)
		case seen[p.Name]:
			return fmt.Errorf("%s.name %q is a duplicate", key, p.Name)
		}
		seen[p.Name] = true
		switch p.Kind {
		case KindUser:
			hasUser = true
		case KindWorld, KindSetup:
		default:
			return fmt.Errorf("%s.kind %q must be %q, %q or %q", key, p.Kind, KindUser, KindWorld, KindSetup)
		}
		if err := validateCommand(key+".exec", p.Exec); err != nil {
			return err
		}
		if len(p.Tools) == 0 {
			return fmt.Errorf("%s.tools must not be empty", key)
		}
		for j, tool := range p.Tools {
			if tool == "" || strings.Contains(tool, "/") {
				return fmt.Errorf("%s.tools[%d] %q must be a non-empty name without \"/\"", key, j, tool)
			}
		}
	}
	if !hasUser {
		return fmt.Errorf("positions must include one of kind %q", KindUser)
	}
	for i, doc := range out.Docs {
		if !filepath.IsLocal(doc) {
			return fmt.Errorf("docs[%d] %q must be a path inside the checkout", i, doc)
		}
	}
	return nil
}
