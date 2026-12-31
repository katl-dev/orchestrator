package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/daixiang0/gci/pkg/config"
	"github.com/daixiang0/gci/pkg/gci"
	"github.com/daixiang0/gci/pkg/log"
	"golang.org/x/mod/modfile"
	gofumpt "mvdan.cc/gofumpt/format"
)

// formatter holds what the passes need to know about a checkout's module.
type formatter struct {
	imports config.Config
	gofumpt gofumpt.Options
}

func newFormatter(root string) (*formatter, error) {
	path := filepath.Join(root, "go.mod")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	mod, err := modfile.Parse(path, data, nil)
	if err != nil {
		return nil, err
	}
	if mod.Module == nil || mod.Go == nil {
		return nil, fmt.Errorf("%s: missing module or go directive", path)
	}
	imports, err := config.YamlConfig{
		Cfg:            config.BoolConfig{SkipGenerated: true},
		SectionStrings: []string{"standard", "default", "prefix(" + mod.Module.Mod.Path + ")"},
	}.Parse()
	if err != nil {
		return nil, err
	}
	log.InitLogger()
	return &formatter{
		imports: *imports,
		gofumpt: gofumpt.Options{
			LangVersion: "go" + mod.Go.Version,
			ModulePath:  mod.Module.Mod.Path,
			Extra:       gofumpt.Extra{GroupParams: true, ClotheReturns: true, BalanceCalls: true},
		},
	}, nil
}

// format groups the imports, then alternates the layout rewriter and gofumpt
// until neither changes anything, since each can expose work for the other.
func (f *formatter) format(name string, src []byte, st *stats) ([]byte, error) {
	_, cur, err := gci.LoadFormat(src, name, f.imports)
	if err != nil {
		return nil, fmt.Errorf("gci: %w", err)
	}
	for range 5 {
		laid, err := rewrite(name, cur, st)
		if err != nil {
			return nil, err
		}
		next, err := gofumpt.Source(laid, f.gofumpt)
		if err != nil {
			return nil, fmt.Errorf("gofumpt: %w", err)
		}
		if bytes.Equal(next, cur) {
			return cur, nil
		}
		cur = next
	}
	return nil, fmt.Errorf("%s: no fixed point", name)
}
