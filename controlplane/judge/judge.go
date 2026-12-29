// Package judge validates stored Journey judge results.
package judge

import (
	"encoding/json"
	"strconv"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

const (
	Role           = "journey-judge"
	InvalidVerdict = "The Journey judge produced no valid verdict."
)

type Result struct {
	Judgements []struct {
		Surprise, Answer, Reason string
		Calls                    []string
	}
	Cause *struct{ Title, Body string }
}

func Decode(attempt controlplane.AttemptRecord, context roles.Context) (Result, bool) {
	var result Result
	if attempt.State != measures.StateEnded || attempt.Outcome != measures.OutcomeDone || attempt.EnvironmentError != "" {
		return result, false
	}
	template, err := roles.Load(Role)
	if err != nil || template.ValidateStoredUnder(attempt.Result, context) != nil {
		return result, false
	}
	err = json.Unmarshal(attempt.Result, &result)
	return result, err == nil && len(result.Judgements) != 0
}

// Covers reports whether there is one answer per surprise, in order.
func (r Result) Covers(count int) bool {
	if len(r.Judgements) != count {
		return false
	}
	for i, judgement := range r.Judgements {
		if judgement.Surprise != strconv.Itoa(i+1) {
			return false
		}
	}
	return true
}

func EvidencePrefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}
