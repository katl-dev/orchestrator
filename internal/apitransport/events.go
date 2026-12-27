package apitransport

// Runner event kinds share the attempt stream with decoded harness events.
const (
	EventRequest  = "request"
	EventTurn     = "turn"
	EventTerminal = "terminal"
)

// TerminalCause is a harness-neutral observation, independent of sign-in.
type TerminalCause string

const (
	CauseExecution   TerminalCause = "execution_failed"
	CauseRefusal     TerminalCause = "validation_refused"
	CauseTimeout     TerminalCause = "timeout"
	CauseLimit       TerminalCause = "limit"
	CauseEnvironment TerminalCause = "environment"
	CauseLease       TerminalCause = "lease_lost"
	CauseUnavailable TerminalCause = "unavailable"
)

func (c TerminalCause) Valid() bool {
	switch c {
	case CauseExecution, CauseRefusal, CauseTimeout, CauseLimit, CauseEnvironment, CauseLease, CauseUnavailable:
		return true
	default:
		return false
	}
}

// ValidationProblem identifies a refused field and its validation complaint.
type ValidationProblem struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

const RedactedCredential = "credential"

// EventOmission describes why an event does not carry its original payload.
type EventOmission struct {
	Redacted  string `json:"Redacted,omitempty"`
	Truncated bool   `json:"Truncated,omitempty"`
}

// TerminalReport can retain the runner's cause when screening withholds details.
type TerminalReport struct {
	Cause    TerminalCause       `json:"cause"`
	Problems []ValidationProblem `json:"problems,omitempty"`
	EventOmission
}
