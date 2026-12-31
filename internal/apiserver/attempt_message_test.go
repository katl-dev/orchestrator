package apiserver

import (
	"database/sql"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
)

// An attempt stored with a lane field reaches the API without one.
func TestAttemptMessageOmitsStoredLane(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	granted, err := store.GrantAttempt(t.Context(), controlplane.Grant{
		WorkItem: "A",
		Role:     "implementer",
		Profile:  "harness/model/effort",
	})
	if err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.ExecContext(t.Context(), "UPDATE attempts SET data = json_set(data, '$.lane', 'b')"); err != nil {
		t.Fatal(err)
	}

	loaded, err := store.Attempt(t.Context(), granted.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := &apiv1.Attempt{
		Id:         granted.ID,
		WorkItem:   "A",
		Role:       "implementer",
		Profile:    "harness/model/effort",
		Generation: 1,
		State:      string(granted.State),
		Granted:    timestamppb.New(granted.Granted),
	}
	if got := attemptMessage(loaded); !proto.Equal(got, want) {
		t.Errorf("attempt message = %v, want %v", got, want)
	}
}
