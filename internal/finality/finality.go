// Package finality reads native execution RPC finality without a depth fallback.
package finality

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-rpc/internal/model"
)

type Head struct {
	Status string       `json:"status"`
	Block  *model.Block `json:"block"`
}
type Snapshot struct {
	Latest    Head `json:"latest"`
	Safe      Head `json:"safe"`
	Finalized Head `json:"finalized"`
}

func Unavailable() Snapshot {
	return Snapshot{Latest: Head{Status: "unavailable"}, Safe: Head{Status: "unavailable"}, Finalized: Head{Status: "unavailable"}}
}

type RPC interface {
	CallContext(context.Context, any, string, ...any) error
}
type AnchorStore interface {
	FinalizedAnchor(context.Context) (*model.Block, error)
	SaveFinalizedAnchor(context.Context, model.Block) error
	FinalityConflict(context.Context) (bool, error)
	MarkFinalityConflict(context.Context) error
}
type Reader struct {
	RPC             RPC
	Store           AnchorStore
	mu              sync.Mutex
	conflicted      bool
	rangeFence      atomic.Bool
	health          indexHealth
	publicationMu   sync.Mutex
	protectedAnchor *model.Block // protected by publicationMu; never read the store under this lock
}

var ErrFinalityConflict = model.ErrFinalityConflict
var ErrFinalizedRollback = model.ErrFinalizedRollback

func (r *Reader) header(ctx context.Context, tag string) Head {
	var raw json.RawMessage
	if err := r.RPC.CallContext(ctx, &raw, "eth_getBlockByNumber", tag, false); err != nil {
		var coded interface{ ErrorCode() int }
		if errors.As(err, &coded) && (coded.ErrorCode() == -32601 || coded.ErrorCode() == -32602) {
			return Head{Status: "unsupported"}
		}
		return Head{Status: "unavailable"}
	}
	if len(raw) == 0 || string(raw) == "null" {
		return Head{Status: "unavailable"}
	}
	var h types.Header
	var declared struct {
		Hash      *common.Hash    `json:"hash"`
		Timestamp *hexutil.Uint64 `json:"timestamp"`
	}
	if json.Unmarshal(raw, &h) != nil || json.Unmarshal(raw, &declared) != nil || h.Number == nil || !h.Number.IsUint64() || declared.Timestamp == nil || declared.Hash == nil || *declared.Hash != h.Hash() {
		return Head{Status: "inconsistent"}
	}
	return Head{Status: "available", Block: &model.Block{Number: h.Number.Uint64(), Hash: h.Hash(), ParentHash: h.ParentHash, Timestamp: h.Time}}
}
func invalidate(h *Head) { h.Status = "inconsistent"; h.Block = nil }
func same(a, b *model.Block) bool {
	return a.Number == b.Number && a.Hash == b.Hash && a.Timestamp == b.Timestamp
}
func (r *Reader) sample(ctx context.Context) (Snapshot, Snapshot) {
	out := Unavailable()
	// Read the lower bounds first so ordinary advancing heads preserve ordering.
	out.Finalized = r.header(ctx, "finalized")
	out.Safe = r.header(ctx, "safe")
	out.Latest = r.header(ctx, "latest")
	observed := out
	heads := []*Head{&out.Finalized, &out.Safe, &out.Latest}
	for _, h := range heads {
		if h.Block != nil {
			canonical := r.header(ctx, hexutil.EncodeUint64(h.Block.Number))
			if canonical.Block == nil {
				if canonical.Status == "inconsistent" {
					invalidate(h)
				} else {
					h.Status = "unavailable"
					h.Block = nil
				}
			} else if !same(h.Block, canonical.Block) {
				invalidate(h)
			}
		}
	}
	for a := 0; a < len(heads); a++ {
		for b := a + 1; b < len(heads); b++ {
			x, y := heads[a], heads[b]
			if x.Block != nil && y.Block != nil && (x.Block.Number > y.Block.Number || (x.Block.Number == y.Block.Number && x.Block.Hash != y.Block.Hash)) {
				invalidate(x)
				invalidate(y)
			}
		}
	}
	return out, observed
}

type readMode uint8

const (
	preflight    readMode = iota // inactive replacement, no writes to the active deployment
	verifyOnly                   // startup or independent Note confirmation
	acceptAnchor                 // indexing worker or explicit anchor check
)

func (r *Reader) read(ctx context.Context, mode readMode) (out Snapshot, err error) {
	// Safe confirmations also depend on the accepted finalized history. A failed
	// fence/anchor check must fail closed for both selectors, including store errors.
	defer func() {
		if err != nil {
			out.Safe = Head{Status: out.Finalized.Status}
		}
	}()
	out, observed := r.sample(ctx)
	observedFinalized := observed.Finalized.Block
	observedLatest := observed.Latest.Block
	// A concurrent reorg can invalidate an otherwise correct sample; retry once.
	if out.Latest.Status == "inconsistent" || out.Safe.Status == "inconsistent" || out.Finalized.Status == "inconsistent" {
		retry, observedRetry := r.sample(ctx)
		out = retry
		if observedFinalized == nil {
			observedFinalized = observedRetry.Finalized.Block
		}
	}
	if r.conflicted || r.rangeFence.Load() {
		invalidate(&out.Finalized)
		return out, ErrFinalityConflict
	}
	if r.Store == nil {
		return out, nil
	}
	fenced, fenceErr := r.Store.FinalityConflict(ctx)
	if fenceErr != nil {
		out.Finalized = Head{Status: "unavailable"}
		return out, fenceErr
	}
	if fenced {
		r.setRangeFence()
		invalidate(&out.Finalized)
		return out, ErrFinalityConflict
	}
	anchor, err := r.Store.FinalizedAnchor(ctx)
	if err != nil {
		out.Finalized = Head{Status: "unavailable"}
		return out, err
	}
	if anchor != nil {
		if mode == acceptAnchor {
			r.protectAnchor(*anchor)
		}
		canonical := r.header(ctx, hexutil.EncodeUint64(anchor.Number))
		if canonical.Block == nil {
			out.Finalized = Head{Status: canonical.Status}
			return out, fmt.Errorf("cannot verify accepted finalized anchor: %s", canonical.Status)
		}
		if canonical.Block.Number != anchor.Number {
			out.Finalized = Head{Status: "inconsistent"}
			return out, errors.New("RPC returned wrong finalized anchor height")
		}
		if (observedFinalized != nil && observedFinalized.Number == anchor.Number && !same(anchor, observedFinalized)) || !same(anchor, canonical.Block) {
			invalidate(&out.Finalized)
			if mode == preflight {
				return out, ErrFinalityConflict
			}
			r.conflicted = true
			r.setRangeFence()
			if err := r.Store.MarkFinalityConflict(ctx); err != nil {
				return out, fmt.Errorf("%w: persist fence: %v", ErrFinalityConflict, err)
			}
			return out, ErrFinalityConflict
		}
		if (observedFinalized != nil && observedFinalized.Number < anchor.Number) || (observedLatest != nil && observedLatest.Number < anchor.Number) {
			out.Finalized = Head{Status: "unavailable"}
			r.health.observe(false)
			return out, errors.New("upstream finality is behind accepted anchor")
		}
	}
	if mode != acceptAnchor {
		if r.rangeFence.Load() {
			invalidate(&out.Finalized)
			return out, ErrFinalityConflict
		}
		return out, nil
	}
	if out.Finalized.Block != nil && (anchor == nil || !same(anchor, out.Finalized.Block)) {
		if store, ok := r.Store.(interface {
			Checkpoint(context.Context) (*model.Block, error)
			Block(context.Context, uint64) (*model.Block, error)
			SaveFinalizedAnchorAt(context.Context, model.Block, *model.Block) error
		}); ok {
			// Native heads remain visible while the indexer reconciles optimistic
			// history. Only a matching indexed block becomes a durable bound.
			cp, e := store.Checkpoint(ctx)
			if e != nil {
				out.Finalized = Head{Status: "unavailable"}
				return out, e
			}
			if cp != nil && out.Finalized.Block.Number <= cp.Number {
				indexed, e := store.Block(ctx, out.Finalized.Block.Number)
				if e != nil {
					out.Finalized = Head{Status: "unavailable"}
					return out, e
				}
				if indexed != nil && *indexed == *out.Finalized.Block {
					e = store.SaveFinalizedAnchorAt(ctx, *out.Finalized.Block, cp)
					if e != nil && !errors.Is(e, model.ErrFinalityChanged) {
						out.Finalized = Head{Status: "unavailable"}
						return out, e
					}
					if e == nil {
						r.protectAnchor(*out.Finalized.Block)
					}
				}
			}
		} else {
			// Non-indexed stores retain their existing native-anchor contract.
			r.protectAnchor(*out.Finalized.Block)
			if err = r.Store.SaveFinalizedAnchor(ctx, *out.Finalized.Block); err != nil {
				out.Finalized = Head{Status: "unavailable"}
				return out, err
			}
		}
	}
	if r.rangeFence.Load() {
		invalidate(&out.Finalized)
		return out, ErrFinalityConflict
	}
	return out, nil
}

// Preflight must not fence a live deployment on behalf of an untrusted
// replacement upstream. The active worker retains ownership until handover.
func (r *Reader) Preflight(ctx context.Context) (Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.read(ctx, preflight)
}

// Verify authenticates native heads without publishing a new anchor or worker
// status. A proven conflict still raises the persistent fence.
func (r *Reader) Verify(ctx context.Context) (Snapshot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.read(ctx, verifyOnly)
}

func (r *Reader) Read(ctx context.Context) Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	out, _ := r.read(ctx, acceptAnchor)
	return out
}

// Check prevents indexing from rolling back history accepted as finalized, even after restart.
func (r *Reader) Check(ctx context.Context) error {
	out, err := r.checkIndex(ctx)
	if err == nil && out.Latest.Status == "inconsistent" {
		return errors.New("inconsistent native latest header")
	}
	return err
}

// protectAnchor publishes persisted or verified native finalized history before
// a database write. It never waits for the database under the publication lock.
func (r *Reader) protectAnchor(anchor model.Block) {
	r.publicationMu.Lock()
	if r.protectedAnchor == nil || anchor.Number > r.protectedAnchor.Number {
		r.protectedAnchor = &anchor
	}
	r.publicationMu.Unlock()
}
