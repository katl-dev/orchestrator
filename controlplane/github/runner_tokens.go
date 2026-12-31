package github

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode"
)

// runnerTokenMargin is how long before expiry a runner token is replaced, so
// that a runner always receives enough time to ask for the next one.
const runnerTokenMargin = 15 * time.Minute

// RunnerTokens mints installation tokens of the runner App. Each is narrowed
// to the target repository and to contents write, which is what a push to an
// attempt ref needs ([docs/design/runner.md#pushes-and-fencing]).
type RunnerTokens struct {
	auth *appTransport

	identityMu sync.Mutex
	identity   appTransport
	appID      int64
}

// NewRunnerTokens prepares to mint tokens for the runner App's installation on
// repository (owner/name).
func NewRunnerTokens(baseURL, repository, appID string, privateKey []byte) (*RunnerTokens, error) {
	if appID == "" || strings.ContainsFunc(appID, unicode.IsSpace) {
		return nil, errors.New("GitHub runner App ID or client ID is required")
	}
	_, _, auth, err := newAppTransport(baseURL, repository, appID, privateKey)
	if err != nil {
		return nil, err
	}
	auth.permissions = map[string]string{"contents": "write"}
	auth.margin = runnerTokenMargin
	// Keep settings reads' rate-limit state independent of token minting.
	return &RunnerTokens{
		auth: auth,
		identity: appTransport{
			baseURL: auth.baseURL,
			appID:   auth.appID,
			key:     auth.key,
			raw:     auth.raw,
			now:     func() time.Time { return auth.now() },
		},
	}, nil
}

// AppID returns the numeric App ID GitHub uses for ruleset bypass actors.
// The configured JWT issuer can instead be the App's client ID.
func (t *RunnerTokens) AppID(ctx context.Context) (int64, error) {
	t.identityMu.Lock()
	defer t.identityMu.Unlock()
	if t.appID != 0 {
		return t.appID, nil
	}
	var app struct{ ID int64 }
	if err := t.identity.readApp(ctx, &app); err != nil {
		return 0, err
	}
	if app.ID <= 0 {
		return 0, errors.New("GitHub returned no runner App ID")
	}
	t.appID = app.ID
	return t.appID, nil
}

// Token returns a token and its expiry. It reuses the previous one until it
// has less than the refresh margin left.
func (t *RunnerTokens) Token(ctx context.Context) (string, time.Time, error) {
	return t.auth.installationToken(ctx)
}
