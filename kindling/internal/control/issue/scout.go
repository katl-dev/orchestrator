package issue

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

const (
	KindScout        = "scout"
	KindArchitecture = "architecture"
	ScoutAdded       = "added"
	ScoutConsolidate = "consolidate"
	ScoutMore        = "more"
	ScoutUnrecorded  = "unrecorded"
)

type Range struct {
	Path  string `json:"path"`
	Line  int    `json:"line"`
	Lines int    `json:"lines"`
}

type Site struct {
	At      Range             `json:"at"`
	Does    string            `json:"does"`
	Used    string            `json:"used"`
	Callers []ledger.Location `json:"callers"`
	Differs string            `json:"differs"`
}

type Candidate struct {
	Added   Range             `json:"added"`
	Does    string            `json:"does"`
	Sites   []Site            `json:"sites"`
	Designs []ledger.Location `json:"designs"`
}

type ScoutReport struct {
	Started    time.Time   `json:"started"`
	Head       string      `json:"head"`
	Searched   []string    `json:"searched"`
	Candidates []Candidate `json:"candidates"`
}
