package apitransport

import "time"

// WorldCall is the JSON record of a world command.
type WorldCall struct {
	Number     uint64     `json:"number"`
	Attempt    string     `json:"attempt"`
	World      string     `json:"world"`
	Purpose    string     `json:"purpose"`
	Position   string     `json:"position"`
	Kind       string     `json:"kind"`
	Tool       string     `json:"tool"`
	Arguments  []string   `json:"arguments"`
	RawRequest []byte     `json:"raw_request,omitempty"`
	Start      time.Time  `json:"start"`
	End        *time.Time `json:"end,omitempty"`
	ExitStatus *int       `json:"exit_status"`
	TimedOut   bool       `json:"timed_out"`
	Refusal    string     `json:"refusal,omitempty"`
	Error      string     `json:"error,omitempty"`
	Withheld   bool       `json:"withheld,omitempty"`
}
