package github

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// Reject reading a moving ref, returning an incomplete or non-text object,
// and treating a GitHub failure as a missing path.
func TestFileAt(t *testing.T) {
	for _, test := range []struct {
		name    string
		object  map[string]any
		want    string
		wantErr error
	}{
		{name: "text", object: map[string]any{"__typename": "Blob", "text": "exact\ntext\n"}, want: "exact\ntext\n"},
		{name: "empty", object: map[string]any{"__typename": "Blob", "text": ""}},
		{name: "missing", wantErr: ErrFileMissing},
		{name: "directory", object: map[string]any{"__typename": "Tree"}, wantErr: ErrNotFile},
		{name: "binary", object: map[string]any{"__typename": "Blob", "isBinary": true}, wantErr: ErrFileBinary},
		{name: "too large", object: map[string]any{"__typename": "Blob", "text": "partial", "isTruncated": true}, wantErr: ErrFileTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := fakeGitHub(t, false, func(w http.ResponseWriter, query fakeQuery) {
				if query.Variables.Expression != "commit:dir/a b.go" || !strings.Contains(query.Query, "object(expression: $expression)") {
					t.Errorf("unexpected file query: %+v", query)
				}
				repositoryReply(t, w, "object", test.object)
			})
			got, err := api.FileAt(t.Context(), "dir/a b.go", "commit")
			if got != test.want || !errors.Is(err, test.wantErr) {
				t.Errorf("FileAt = %q, %v, want %q, %v", got, err, test.want, test.wantErr)
			}
		})
	}
	t.Run("GitHub failure", func(t *testing.T) {
		api := fakeGitHub(t, false, func(w http.ResponseWriter, _ fakeQuery) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		if _, err := api.FileAt(t.Context(), "file", "commit"); err == nil || errors.Is(err, ErrFileMissing) {
			t.Errorf("FileAt GitHub failure = %v", err)
		}
	})
}
