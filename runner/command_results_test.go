package runner

import "testing"

// Reject reusing a sequence number after all earlier uploads are acknowledged.
func TestCommandResultNumbersSurviveAcknowledgementAndRestart(t *testing.T) {
	cfg := Config{Root: t.TempDir()}
	r := testRunner(t, cfg)
	if err := r.recordCommandResult("attempt", "prepare", "first", unitState{}); err != nil {
		t.Fatal(err)
	}
	if err := r.dropCommandResults("attempt", 1); err != nil {
		t.Fatal(err)
	}
	restarted := testRunner(t, cfg)
	if err := restarted.recordCommandResult("attempt", "check-1", "second", unitState{TimedOut: true, ExitStatus: -1}); err != nil {
		t.Fatal(err)
	}
	results, err := restarted.pendingCommandResults("attempt")
	if err != nil || len(results) != 1 || results[0].GetNumber() != 2 ||
		results[0].GetOutcome() != "timed_out" || results[0].GetExitStatus() != -1 || results[0].GetMachineDigest() != "second" {
		t.Fatalf("pending commands = %v (error %v), want command 2 with timeout under the second digest", results, err)
	}
}
