//go:build runnerhost && linux

package sandbox

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
)

func TestSandboxAccount(t *testing.T) {
	ca := os.Getenv("SETER_IMAGE_CA_BUNDLE")
	if ca == "" {
		t.Fatal("the development shell must provide SETER_IMAGE_CA_BUNDLE")
	}
	path := os.Getenv("SETER_SANDBOX_TEST_PATH")
	if path == "" {
		t.Fatal("the development shell must provide SETER_SANDBOX_TEST_PATH")
	}
	closureFile := os.Getenv("SETER_SANDBOX_TEST_CLOSURE")
	if closureFile == "" {
		t.Fatal("the development shell must provide SETER_SANDBOX_TEST_CLOSURE")
	}
	data, err := os.ReadFile(closureFile)
	if err != nil {
		t.Fatal(err)
	}
	closure := strings.Fields(string(data))
	if len(closure) == 0 {
		t.Fatal("the sandbox test closure is empty")
	}
	env := Env{Vars: map[string]string{"PATH": path}, Closure: closure}
	check := Box{Env: env, CA: ca, Work: t.TempDir(), WorkWrite: true}
	launch := Box{Env: env, CA: ca, Work: t.TempDir(), Network: true, Launch: t.TempDir(), Harness: closure[:1]}

	for _, tc := range []struct {
		name string
		box  Box
	}{
		{"check", check},
		{"agent", launch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd, closeFiles, err := tc.box.Command(ctx, []string{
				"/bin/sh",
				"-ec",
				`
				id -un
				id -gn
				cat /etc/passwd
				printf '\0'
				cat /etc/group
				for file in /etc/passwd /etc/group; do
					if (printf 'extra\n' >> "$file") 2>/dev/null; then
						printf 'could append to %s\n' "$file" >&2
						exit 1
					fi
				done
			`,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer closeFiles()
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("sandbox account probe: %v\n%s", err, output)
			}
			want := fmt.Sprintf("agent\nagent\nagent:x:%d:%d::%s:/bin/sh\n\x00agent:x:%d:\n", os.Getuid(), os.Getgid(), agent.HomeDir, os.Getgid())
			if string(output) != want {
				t.Errorf("sandbox account output = %q, want %q", output, want)
			}
		})
	}
}
