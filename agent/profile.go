package agent

import (
	"fmt"
	"strings"
	"unicode"
)

// Profile selects how an attempt runs. Its text form is "harness/model/effort".
type Profile struct {
	Harness string
	Model   string // alias, resolved to a model ID by configuration
	Effort  string // one of the harness's Capabilities.Efforts
}

// ParseProfile parses the text form. Configuration validates the component values.
func ParseProfile(s string) (Profile, error) {
	parts := strings.Split(s, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" ||
		strings.ContainsFunc(s, unicode.IsSpace) {
		return Profile{}, fmt.Errorf("profile %q: want harness/model/effort", s)
	}

	return Profile{Harness: parts[0], Model: parts[1], Effort: parts[2]}, nil
}

func (p Profile) String() string {
	return p.ModelAlias() + "/" + p.Effort
}

// ModelAlias is the configuration key for the profile's model.
//
// Deliberate duplication: kindling/internal/agent defines the key for its own
// Profile. Share this method once kindling uses agent.Profile directly.
func (p Profile) ModelAlias() string {
	return p.Harness + "/" + p.Model
}
