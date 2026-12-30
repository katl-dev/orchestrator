package issue

import (
	"testing"
	"time"
)

func TestOriginGeneration(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    Origin
		want int
	}{
		{"keyed draft", Origin{For: 1, Key: "a-draft"}, 0},
		{"legacy triage filing", Origin{For: 1, Started: time.Unix(5, 0)}, 1},
		{"recorded", Origin{For: 1, Key: "triage-5", Generation: 2}, 2},
	} {
		if got := tc.o.ChainGeneration(); got != tc.want {
			t.Errorf("%s: generation = %d, want %d", tc.name, got, tc.want)
		}
	}
}
