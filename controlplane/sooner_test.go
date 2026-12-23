package controlplane

import (
	"testing"
	"time"
)

// Reject plain min and a next < current comparison, which can lose a poll.
func TestSoonerKeepsPositiveOverZero(t *testing.T) {
	for _, tc := range []struct {
		name                string
		current, next, want time.Duration
	}{
		{"first poll", 0, 5 * time.Second, 5 * time.Second},
		{"no new poll", 5 * time.Second, 0, 5 * time.Second},
		{"current sooner", 3 * time.Second, 5 * time.Second, 3 * time.Second},
		{"next sooner", 5 * time.Second, 3 * time.Second, 3 * time.Second},
		{"neither polls", 0, 0, 0},
		{"negative next", 5 * time.Second, -time.Second, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Sooner(tc.current, tc.next); got != tc.want {
				t.Errorf("Sooner(%v, %v) = %v, want %v", tc.current, tc.next, got, tc.want)
			}
		})
	}
}
