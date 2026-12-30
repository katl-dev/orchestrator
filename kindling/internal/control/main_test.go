package control

import (
	"fmt"
	"os"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
)

func TestMain(m *testing.M) {
	os.Exit(runControlTests(m))
}

func runControlTests(m *testing.M) int {
	if err := gitwstest.IsolateGit(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	// Delivery tests share the default shell and sandbox stubs. Tests that
	// override these tools on PATH use a serial fixture.
	bin, err := os.MkdirTemp("", "kindling-control-tools-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(bin) }()
	path := os.Getenv("PATH")
	if err := writeDeliveryTools(bin, path); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := os.Setenv("PATH", bin+string(os.PathListSeparator)+path); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}
