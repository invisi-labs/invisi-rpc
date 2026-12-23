package finality

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrIndexUnavailable = errors.New("indexer has not completed a healthy step")

// Only the worker can enable compact reads. No chain data is cached here.
// Never hold this lock across a database operation or upstream call.
type indexHealth struct {
	mu          sync.Mutex
	verified    bool
	lastSuccess time.Time
}

func (h *indexHealth) observe(verified bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.verified = verified
	if !verified {
		h.lastSuccess = time.Time{}
	}
}

// A missing native finalized tag can still allow ordinary indexing, but it
// cannot authorize compact reads against an old durable anchor.
func (r *Reader) checkIndex(ctx context.Context) (Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out, err := r.read(ctx, acceptAnchor)
	r.health.observe(err == nil && out.Latest.Status == "available" && out.Latest.Block != nil &&
		out.Finalized.Status == "available" && out.Finalized.Block != nil)
	return out, err
}

// FinishStep includes idle polls and runs after the transaction has finished.
func (r *Reader) FinishStep(stepErr error) {
	h := &r.health
	h.mu.Lock()
	defer h.mu.Unlock()
	if stepErr == nil && h.verified {
		h.lastSuccess = time.Now()
	} else {
		h.lastSuccess = time.Time{}
	}
	h.verified = false
}

func (r *Reader) Health(maxIdle time.Duration) error {
	if r.rangeFence.Load() {
		return ErrFinalityConflict
	}
	h := &r.health
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastSuccess.IsZero() || time.Since(h.lastSuccess) > maxIdle {
		return ErrIndexUnavailable
	}
	return nil
}

// LiveVerifier supplies status and Note confirmation without advancing the
// worker's anchor. A verified conflict still fences the active deployment.
type LiveVerifier struct{ Reader *Reader }

func (v LiveVerifier) Read(ctx context.Context) Snapshot {
	heads, _ := v.Reader.Verify(ctx)
	return heads
}
