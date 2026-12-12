package github

import (
	"context"
	"time"
)

// runnerTokenMargin is how long before expiry a runner token is replaced, so
// that a runner always receives enough time to ask for the next one.
const runnerTokenMargin = 15 * time.Minute

// RunnerTokens mints installation tokens of the runner App. Each is narrowed
// to the target repository and to contents write, which is what a push to an
// attempt ref needs ([docs/design/runner.md#pushes-and-fencing]).
type RunnerTokens struct{ auth *appTransport }

// NewRunnerTokens prepares to mint tokens for the runner App's installation on
// repository (owner/name).
func NewRunnerTokens(baseURL, repository, appID string, privateKey []byte) (*RunnerTokens, error) {
	_, _, auth, err := newAppTransport(baseURL, repository, appID, privateKey)
	if err != nil {
		return nil, err
	}
	auth.permissions = map[string]string{"contents": "write"}
	auth.margin = runnerTokenMargin
	return &RunnerTokens{auth: auth}, nil
}

// Token returns a token and its expiry. It reuses the previous one until it
// has less than the refresh margin left.
func (t *RunnerTokens) Token(ctx context.Context) (string, time.Time, error) {
	return t.auth.installationToken(ctx)
}
