package logread

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

// DownloadBudget bounds time spent fetching optional log evidence.
const DownloadBudget = 5 * time.Second

type JobLogSource interface {
	JobLog(context.Context, int64, int) ([]byte, error)
}

func Download(ctx context.Context, source JobLogSource, id int64) ([]byte, error) {
	if id == 0 {
		return nil, errors.New("check run ID unavailable")
	}
	logCtx, cancel := context.WithTimeout(ctx, DownloadBudget)
	defer cancel()
	for delay := 50 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		log, err := source.JobLog(logCtx, id, apitransport.MaxLeaseFilesSize)
		var status *github.StatusError
		if err == nil || logCtx.Err() != nil || errors.Is(err, github.ErrNotFound) ||
			errors.As(err, &status) && (status.Status == http.StatusNotFound || status.Status == http.StatusGone) {
			return log, err
		}
		// Retry within the diagnostic download budget, including signed
		// storage errors. Each call obtains a fresh download URL.
		select {
		case <-logCtx.Done():
			return nil, logCtx.Err()
		case <-time.After(delay/2 + rand.N(delay/2)):
		}
	}
}

// LogCut is a diagnostic excerpt and the reader intent that produced it.
type LogCut struct {
	CheckID    int64    `json:"check_id,omitempty"`
	Generation int64    `json:"generation,omitempty"`
	LogDigest  string   `json:"log_digest,omitempty"`
	Lines      []string `json:"lines,omitempty"`
	Fallback   bool     `json:"fallback,omitempty"`
	Done       bool     `json:"done,omitempty"`
}

func (cut *LogCut) Prepare(generation int64, log []byte) {
	cut.Generation, cut.LogDigest = generation, fmt.Sprintf("%x", sha256.Sum256(log))
	cut.Lines = Tail(log)
}

func (cut *LogCut) record(excerpt Excerpt) {
	cut.Lines, cut.Fallback, cut.Done = excerpt.Lines, excerpt.Fallback, true
}

func (cut *LogCut) UseFallback() {
	if cut.Generation == 0 {
		cut.Lines = []string{"Job log unavailable."}
	}
	cut.Fallback, cut.Done = true, true
}

// Finish applies the reader's selection only to the exact log it numbered.
func (cut *LogCut) Finish(ctx context.Context, source JobLogSource, attempt controlplane.AttemptRecord, log []byte) error {
	cut.UseFallback()
	if attempt.State != measures.StateEnded || attempt.Outcome != measures.OutcomeDone || attempt.EnvironmentError != "" {
		return nil
	}
	if log == nil {
		var err error
		log, err = Download(ctx, source, cut.CheckID)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
	}
	if fmt.Sprintf("%x", sha256.Sum256(log)) == cut.LogDigest {
		cut.record(Cut(attempt, log))
	}
	return nil
}
