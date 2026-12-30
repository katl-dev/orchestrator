package issue

import (
	"time"
)

const (
	KindScout          = "scout"
	KindArchitecture   = "architecture"
	OutcomeStructured  = "structured"
	OutcomeRestructure = "restructure"
	OutcomeMore        = "more"
	ScoutAdded         = "added"
	ScoutConsolidate   = "consolidate"
	ScoutMore          = "more"
	ScoutUnrecorded    = "unrecorded"
)

type Location struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

type Range struct {
	Path  string `json:"path"`
	Line  int    `json:"line"`
	Lines int    `json:"lines"`
}

type Site struct {
	At      Range      `json:"at"`
	Does    string     `json:"does"`
	Used    string     `json:"used"`
	Callers []Location `json:"callers"`
	Differs string     `json:"differs"`
}

type Candidate struct {
	Added   Range      `json:"added"`
	Does    string     `json:"does"`
	Sites   []Site     `json:"sites"`
	Designs []Location `json:"designs"`
}

type Instance struct {
	What       string     `json:"what"`
	Added      Location   `json:"added"`
	Existing   []Location `json:"existing"`
	Relation   string     `json:"relation"`
	Risk       string     `json:"risk"`
	Divergence string     `json:"divergence"`
	Cost       string     `json:"cost"`
	Decision   string     `json:"decision"`
	Reason     string     `json:"reason"`
	Revisit    string     `json:"revisit"`
}

type ScoutReport struct {
	Started    time.Time   `json:"started"`
	Head       string      `json:"head"`
	Searched   []string    `json:"searched"`
	Candidates []Candidate `json:"candidates"`
}
