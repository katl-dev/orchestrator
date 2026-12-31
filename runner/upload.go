package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/pathname"
	"github.com/katl-dev/orchestrator/target"
)

const (
	maxEventBatch      = 256
	maxEventBatchBytes = 512 << 10
	maxLogChunk        = 256 << 10
)

func (r *Runner) upload(ctx context.Context) error {
	r.mu.Lock()
	ids := slices.Sorted(maps.Keys(r.attempts))
	r.mu.Unlock()
	for _, id := range ids {
		err := r.uploadAttempt(ctx, id)
		switch status.Code(err) {
		case codes.OK, codes.NotFound, codes.PermissionDenied:
			// Sync supplies the stop and acknowledgement for a lost lease.
		default:
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startWaiting(ctx)
}

// reportable reports whether the lease's identity can name the attempt's
// report directory. Only such an attempt has a log.
func (a *attempt) reportable() bool {
	return pathname.ValidComponent(a.lease.GetWorkItem()) && attemptIDPattern.MatchString(a.lease.GetAttemptId())
}

func (r *Runner) uploadAttempt(ctx context.Context, id string) error {
	r.mu.Lock()
	a := r.attempts[id]
	r.mu.Unlock()
	if a == nil {
		return nil
	}
	request := &apiv1.UploadRequest{AttemptId: id, Generation: a.lease.GetGeneration()}

	for {
		r.mu.Lock()
		batch := eventBatch(a.pending, a.eventsAcked)
		acceptsTerminalEvents := r.acceptsTerminalEvents
		if len(batch) > 0 && a.phase == started && batch[len(batch)-1].GetSequence() > a.eventsTotal {
			// Preserve the sequence through the end of a possibly delivered
			// batch even if the upload response is lost. In a finished turn
			// eventsTotal is replaced with the turn's final sequence.
			updated := *a
			updated.eventsTotal = batch[len(batch)-1].GetSequence()
			if err := r.saveAttempt(&updated); err != nil {
				r.mu.Unlock()
				return err
			}
			a.eventsTotal = updated.eventsTotal
		}
		r.mu.Unlock()
		if len(batch) == 0 {
			break
		}
		if !acceptsTerminalEvents {
			// Older control planes accept any valid JSON as turn data. Keep
			// the pending event intact and change only its outgoing kind.
			// RecordEvents keys on attempt and sequence, so a retry with
			// either kind is a no-op if the event is already stored.
			for i, event := range batch {
				if event.GetKind() == apitransport.EventTerminal {
					outgoing := proto.CloneOf(event)
					outgoing.Kind = apitransport.EventTurn
					batch[i] = outgoing
				}
			}
		}
		request.Body = &apiv1.UploadRequest_Events{Events: &apiv1.EventBatch{Events: batch}}
		response, err := r.sendUpload(ctx, request)
		if err != nil {
			return err
		}
		if response.GetEventsEnd() < batch[len(batch)-1].GetSequence() {
			return status.Error(codes.Internal, "upload did not acknowledge the event batch")
		}
		r.mu.Lock()
		updated := *a
		updated.eventsAcked = response.GetEventsEnd()
		if err := r.saveAttempt(&updated); err != nil {
			r.mu.Unlock()
			return err
		}
		a.eventsAcked = updated.eventsAcked
		n := 0
		for n < len(a.pending) && a.pending[n].GetSequence() <= a.eventsAcked {
			n++
		}
		a.pending = slices.Delete(a.pending, 0, n)
		r.mu.Unlock()
	}

	// The first preparation has no recorded log. A rebase waiting after
	// a turn can still send that turn's durable log prefix.
	r.mu.Lock()
	preparing := a.phase == waiting && a.rebaseTurn == nil
	r.mu.Unlock()
	if a.reportable() && !preparing {
		if err := r.uploadLog(ctx, a, request, r.layout.reports(a.lease.GetWorkItem(), id).log); err != nil {
			return err
		}
	}
	if err := r.uploadRoundFiles(ctx, id, request); err != nil {
		return err
	}
	if err := r.uploadCommandResults(ctx, id, request); err != nil {
		return err
	}

	r.mu.Lock()
	latest, held := a.usageLatest, a.usageHeld
	r.mu.Unlock()
	if latest.GetSequence() > held {
		request.Body = &apiv1.UploadRequest_Usage{Usage: latest}
		response, err := r.sendUpload(ctx, request)
		if err != nil {
			return err
		}
		r.mu.Lock()
		updated := *a
		updated.usageHeld = response.GetUsageSequence()
		err = r.saveAttempt(&updated)
		if err == nil {
			a.usageHeld = updated.usageHeld
		}
		r.mu.Unlock()
		if err != nil {
			return err
		}
	}

	if a.lease.GetRole() == "journey-runner" {
		r.mu.Lock()
		send := a.phase == ended && !a.worldCallsHeld
		r.mu.Unlock()
		if send {
			complete, err := r.uploadJourneyCalls(ctx, a, request)
			if err != nil || !complete {
				return err
			}
			r.mu.Lock()
			a.worldCallsHeld = true
			r.mu.Unlock()
		}
	}
	return r.uploadResult(ctx, a, request)
}

// stageWorldCalls runs with the mutex held. The published directory freezes
// screened bytes before the first upload, so chunk replay survives a restart
// or credential refresh. The local record remains available to its world.
func (r *Runner) stageWorldCalls(a *attempt) error {
	item, id := a.lease.GetWorkItem(), a.lease.GetAttemptId()
	dest := r.layout.worldUploadDir(item, id)
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	calls, err := readWorldCalls(r.layout.worldReportsDir(item, id))
	if err != nil {
		return err
	}
	calls = slices.DeleteFunc(calls, func(record recordedWorldCall) bool {
		return record.call.Purpose == target.PurposeDevelop
	})
	if len(calls) == 0 {
		return nil
	}
	if a.signIn.harness == nil {
		profile, harness, _, err := r.attemptHarness(a.lease)
		if err != nil {
			a.signIn.err = errors.New("could not recover the sign-in adapter")
		} else {
			r.restoreSignIn(a, profile, harness)
		}
	}
	patterns, scanErr := a.signIn.patterns()
	if scanErr != nil {
		slog.Warn("scan world calls for model sign-in", "attempt", id, "err", scanErr)
	}
	stage, err := os.MkdirTemp(filepath.Dir(dest), ".world-upload-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	for _, record := range calls {
		data, err := r.screenWorldCall(a, record, patterns, scanErr)
		if err != nil {
			return err
		}
		name := fmt.Sprintf("%d.json", record.call.Number)
		if err := os.WriteFile(filepath.Join(stage, name), data, 0o600); err != nil {
			return err
		}
	}
	return os.Rename(stage, dest)
}

func (r *Runner) uploadJourneyCalls(ctx context.Context, a *attempt, request *apiv1.UploadRequest) (bool, error) {
	if !a.reportable() {
		return true, nil
	}
	r.mu.Lock()
	err := r.stageWorldCalls(a)
	r.mu.Unlock()
	var calls []recordedWorldCall
	if err == nil {
		calls, err = readWorldCalls(r.layout.worldUploadDir(a.lease.GetWorkItem(), request.GetAttemptId()))
	}
	if err != nil {
		slog.Warn("world call record unreadable", "attempt", request.GetAttemptId(), "err", err)
		// A corrupt record can settle without evidence. Retry local I/O
		// failures on a later pass without blocking other attempts' uploads.
		return errors.Is(err, errCorruptWorldCall), nil
	}
	if err := r.uploadWorldCalls(ctx, request, calls); err != nil {
		return false, err
	}
	return true, nil
}

// uploadWorldCalls sends the screened records whole, including refusals.
func (r *Runner) uploadWorldCalls(ctx context.Context, request *apiv1.UploadRequest, calls []recordedWorldCall) error {
	for _, record := range calls {
		size := int64(len(record.data))
		for offset := int64(0); offset < size; {
			end := min(offset+maxLogChunk, size)
			request.Body = &apiv1.UploadRequest_WorldCall{WorldCall: &apiv1.WorldCallChunk{
				Number: int64(record.call.Number),
				Size:   size,
				Offset: offset,
				Data:   record.data[offset:end],
			}}
			response, err := r.sendUpload(ctx, request)
			if err != nil {
				return err
			}
			if response.GetWorldCallEnd() < end {
				return status.Error(codes.Internal, "upload did not acknowledge the world call chunk")
			}
			offset = response.GetWorldCallEnd()
		}
	}
	return nil
}

// uploadRoundFiles sends the outbox's rounds in order and drops each the
// control plane holds.
//
// Deliberate duplication: uploadCommandResults also sends ordered entries and
// deletes the acknowledged prefix. Share the loop when another outbox needs
// the same send and acknowledgement contract.
func (r *Runner) uploadRoundFiles(ctx context.Context, id string, request *apiv1.UploadRequest) error {
	rounds, err := r.pendingRoundFiles(id)
	if err != nil {
		return err
	}
	for _, files := range rounds {
		request.Body = &apiv1.UploadRequest_RoundFiles{RoundFiles: files}
		response, err := r.sendUpload(ctx, request)
		if err != nil {
			return err
		}
		if response.GetRoundFilesEnd() < files.GetRound() {
			return status.Error(codes.Internal, "upload did not acknowledge the round files")
		}
		if err := r.dropRoundFiles(id, response.GetRoundFilesEnd()); err != nil {
			return err
		}
	}
	return nil
}

// Deliberate duplication: uploadRoundFiles also sends ordered entries and
// deletes the acknowledged prefix. Share the loop when another outbox needs
// the same send and acknowledgement contract.
func (r *Runner) uploadCommandResults(ctx context.Context, id string, request *apiv1.UploadRequest) error {
	results, err := r.pendingCommandResults(id)
	if err != nil {
		return err
	}
	for _, result := range results {
		request.Body = &apiv1.UploadRequest_CommandResult{CommandResult: result}
		response, err := r.sendUpload(ctx, request)
		if err != nil {
			return err
		}
		if response.GetCommandResultsEnd() < result.GetNumber() {
			return status.Error(codes.Internal, "upload did not acknowledge the command result")
		}
		if err := r.dropCommandResults(id, response.GetCommandResultsEnd()); err != nil {
			return err
		}
	}
	return nil
}

// uploadResult sends a result the last sync left out for size. An OK response
// means the control plane holds it, and settlement then acknowledges it.
func (r *Runner) uploadResult(ctx context.Context, a *attempt, request *apiv1.UploadRequest) error {
	r.mu.Lock()
	result := a.result
	send := r.resultReady(a) && a.resultDeferred && !a.resultUploaded
	r.mu.Unlock()
	if !send {
		return nil
	}
	request.Body = &apiv1.UploadRequest_Result{Result: result}
	if proto.Size(request) > apitransport.MaxMessageSize {
		// No call can carry it, and sending it would fail every pass and hold
		// back the attempts after this one. It stays in the local store.
		return nil
	}
	if _, err := r.sendUpload(ctx, request); err != nil {
		return err
	}
	r.mu.Lock()
	a.resultUploaded = true
	r.mu.Unlock()
	return nil
}

// eventBatch copies pointers to immutable events so the watcher can append
// events while the RPC is in flight.
func eventBatch(pending []*apiv1.AttemptEvent, acked int64) []*apiv1.AttemptEvent {
	var batch []*apiv1.AttemptEvent
	size := 0
	for _, event := range pending {
		if len(batch) == maxEventBatch || event.GetSequence() != acked+1+int64(len(batch)) {
			break
		}
		// Include the repeated-message framing in the batch size.
		size += proto.Size(&apiv1.EventBatch{Events: []*apiv1.AttemptEvent{event}})
		if size > maxEventBatchBytes {
			break
		}
		batch = append(batch, event)
	}
	return batch
}

func (r *Runner) uploadLog(ctx context.Context, a *attempt, request *apiv1.UploadRequest, path string) error {
	log, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	info, err := log.Stat()
	if err != nil {
		return err
	}
	buf := make([]byte, maxLogChunk)
	for {
		end := info.Size()
		r.mu.Lock()
		offset := a.logAcked
		// Outside a running turn the durable total bounds the log prefix,
		// including when an interrupted preparation left more bytes on disk.
		if a.phase != started {
			end = min(end, a.logTotal)
		}
		r.mu.Unlock()
		if offset >= end {
			return nil
		}
		chunk := buf[:min(int64(len(buf)), end-offset)]
		if _, err := log.ReadAt(chunk, offset); err != nil {
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("attempt log shrank during upload: %w", err)
			}
			return err
		}
		request.Body = &apiv1.UploadRequest_Log{Log: &apiv1.LogChunk{Offset: offset, Data: chunk}}
		response, err := r.sendUpload(ctx, request)
		if err != nil {
			return err
		}
		if response.GetLogEnd() < offset+int64(len(chunk)) {
			return status.Error(codes.Internal, "upload did not acknowledge the log chunk")
		}
		r.mu.Lock()
		updated := *a
		updated.logAcked = response.GetLogEnd()
		if err := r.saveAttempt(&updated); err != nil {
			r.mu.Unlock()
			return err
		}
		a.logAcked = updated.logAcked
		r.mu.Unlock()
	}
}

func (r *Runner) sendUpload(ctx context.Context, request *apiv1.UploadRequest) (*apiv1.UploadResponse, error) {
	call, cancel := r.apiContext(ctx)
	defer cancel()
	return r.cfg.Client.Upload(call, request)
}
