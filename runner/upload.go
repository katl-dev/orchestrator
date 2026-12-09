package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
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
	return nil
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
		r.mu.Unlock()
		if len(batch) == 0 {
			break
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

	item := a.lease.GetWorkItem()
	if pathComponent(item) && attemptIDPattern.MatchString(id) {
		if err := r.uploadLog(ctx, a, request, r.layout.reports(item, id).log); err != nil {
			return err
		}
	}

	r.mu.Lock()
	latest, held := a.usageLatest, a.usageHeld
	r.mu.Unlock()
	if latest.GetSequence() <= held {
		return nil
	}
	request.Body = &apiv1.UploadRequest_Usage{Usage: latest}
	response, err := r.sendUpload(ctx, request)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	updated := *a
	updated.usageHeld = response.GetUsageSequence()
	if err := r.saveAttempt(&updated); err != nil {
		return err
	}
	a.usageHeld = updated.usageHeld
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
		r.mu.Lock()
		offset := a.logAcked
		r.mu.Unlock()
		if offset >= info.Size() {
			return nil
		}
		chunk := buf[:min(int64(len(buf)), info.Size()-offset)]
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
