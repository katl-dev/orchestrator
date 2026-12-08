package agent_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/codex"
	"github.com/katl-dev/orchestrator/agent/fake"
)

func TestUsageReportFoldsEvents(t *testing.T) {
	stream := strings.NewReader(`{"Kind":"usage","UsageDelta":{"Input":11,"Output":3,"CacheRead":7,"CacheWriteShort":5}}
{"Kind":"load","Load":{"Kind":"start","Tokens":{"Input":11,"CacheRead":7,"CacheWriteShort":5}}}
{"Kind":"compaction","Compaction":{"Count":1}}
{"Kind":"usage","UsageDelta":{"ModelID":"other","Input":4,"Output":1,"CacheWriteUnstated":2}}
{"Kind":"load","Load":{"Kind":"compaction","ModelID":"other","Tokens":{"Input":4,"CacheWriteUnstated":2}}}
{"Kind":"compaction","Compaction":{"Count":2}}
{"Kind":"usage","UsageDelta":{"Input":2,"Output":8,"CacheRead":3,"CacheWriteLong":9}}
{"Kind":"load","Load":{"Kind":"compaction","Tokens":{"Input":2,"CacheRead":3,"CacheWriteLong":9}}}
{"Kind":"compaction","Compaction":{"Count":3}}
{"Kind":"usage","UsageDelta":{"Input":6,"CacheRead":5,"CacheWriteLong":1}}
{"Kind":"load","Load":{"Kind":"compaction","Tokens":{"Input":6,"CacheRead":5,"CacheWriteLong":1}}}
{"Kind":"end","End":"done"}
`)
	harness := fake.New("", nil)
	report := agent.NewUsageReport(harness.Capabilities(), "configured")
	if err := harness.Decode(nil, stream, func(event agent.Event) error {
		report.Add(event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	wantTokens := map[string]agent.Tokens{
		"configured": {Input: 19, Output: 11, CacheRead: 15, CacheWriteShort: 5, CacheWriteLong: 10},
		"other":      {Input: 4, Output: 1, CacheWriteUnstated: 2},
	}
	wantLoads := map[agent.LoadKind]map[string]agent.Tokens{
		agent.LoadStart: {
			"configured": {Input: 11, CacheRead: 7, CacheWriteShort: 5},
		},
		agent.LoadCompaction: {
			"configured": {Input: 8, CacheRead: 8, CacheWriteLong: 10},
			"other":      {Input: 4, CacheWriteUnstated: 2},
		},
	}
	if !reflect.DeepEqual(report.Tokens, wantTokens) {
		t.Errorf("tokens = %+v, want %+v", report.Tokens, wantTokens)
	}
	if !reflect.DeepEqual(report.Loads, wantLoads) {
		t.Errorf("loads = %+v, want %+v", report.Loads, wantLoads)
	}
	if report.Compactions != 3 {
		t.Errorf("compactions = %d, want 3", report.Compactions)
	}
}

func TestUsageReportObservationFlagsWithoutEvents(t *testing.T) {
	for _, test := range []struct {
		name         string
		capabilities agent.Capabilities
		observed     bool
	}{
		{"fake", fake.New("", nil).Capabilities(), true},
		{"codex", codex.New("/tools/codex", "/state/codex").Capabilities(), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := agent.NewUsageReport(test.capabilities, "configured")
			if report.LoadsObserved != test.observed || report.CompactionsObserved != test.observed {
				t.Errorf("loads observed = %t, compactions observed = %t, want both %t", report.LoadsObserved, report.CompactionsObserved, test.observed)
			}
			if len(report.Loads) != 0 {
				t.Errorf("loads = %+v, want zero loads", report.Loads)
			}
		})
	}
}
