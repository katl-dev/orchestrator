package agent

import (
	"testing"
	"time"
)

func TestRequestWait(t *testing.T) {
	for _, test := range []struct {
		name         string
		capabilities Capabilities
		want         time.Duration
	}{
		{name: "undeclared", capabilities: Capabilities{}, want: 2 * time.Minute},
		{name: "declared", capabilities: Capabilities{CommandWait: 10 * time.Second}, want: 10 * time.Second},
		{name: "negative", capabilities: Capabilities{CommandWait: -time.Second}, want: 2 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.capabilities.RequestWait(); got != test.want {
				t.Errorf("RequestWait() = %s, want %s", got, test.want)
			}
		})
	}
}
