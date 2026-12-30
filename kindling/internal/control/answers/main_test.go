package answers_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
)

func TestMain(m *testing.M) {
	if err := gitwstest.IsolateGit(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}
