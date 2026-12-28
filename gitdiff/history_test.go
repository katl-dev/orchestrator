package gitdiff

import (
	"errors"
	"slices"
	"testing"
)

// Reject accepting any output other than an explicit false or dropping a Git error.
func TestRequireFullHistory(t *testing.T) {
	gitErr := errors.New("git failed")
	for _, tc := range []struct {
		name   string
		output string
		gitErr error
		want   error
	}{
		{name: "full", output: "false\n"},
		{name: "shallow", output: "true\n", want: ErrIncompleteHistory},
		{name: "empty", want: ErrIncompleteHistory},
		{name: "echoed flag", output: "--is-shallow-repository\n", want: ErrIncompleteHistory},
		{name: "git error", output: "false\n", gitErr: gitErr, want: gitErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git := func(args ...string) ([]byte, error) {
				if want := []string{"rev-parse", "--is-shallow-repository"}; !slices.Equal(args, want) {
					t.Fatalf("git arguments = %q, want %q", args, want)
				}
				return []byte(tc.output), tc.gitErr
			}
			if err := RequireFullHistory(git); !errors.Is(err, tc.want) {
				t.Fatalf("RequireFullHistory = %v, want %v", err, tc.want)
			}
		})
	}
}
