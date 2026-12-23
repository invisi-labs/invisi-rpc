package finality

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestIndexerHealthTracksCompletionAndFence(t *testing.T) {
	r, _, _ := testReader()
	ctx := context.Background()
	const maxIdle = 2 * time.Minute
	assert := func(want error) {
		t.Helper()
		if got := r.Health(maxIdle); !errors.Is(got, want) {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	assert(ErrIndexUnavailable)
	if err := r.Check(ctx); err != nil {
		t.Fatal(err)
	}
	assert(ErrIndexUnavailable) // admission alone is not a completed step
	r.FinishStep(nil)
	assert(nil)
	r.health.lastSuccess = time.Now().Add(-time.Minute)
	assert(nil) // a long poll interval is valid
	r.health.lastSuccess = time.Now().Add(-3 * time.Minute)
	assert(ErrIndexUnavailable)
	if err := r.Check(ctx); err != nil {
		t.Fatal(err)
	}
	r.FinishStep(errors.New("failed publication"))
	assert(ErrIndexUnavailable)
	if err := r.Check(ctx); err != nil {
		t.Fatal(err)
	}
	r.FinishStep(nil)
	assert(nil)
	r.setRangeFence()
	assert(ErrFinalityConflict)
}

func TestOrdinaryIndexingAloneCannotAuthorizeCompactReads(t *testing.T) {
	for _, tag := range []string{"latest", "finalized"} {
		t.Run(tag, func(t *testing.T) {
			r, f, store := testReader()
			ctx := context.Background()
			r.FinishStep(r.Check(ctx))
			if store.block == nil || r.Health(time.Minute) != nil {
				t.Fatal("missing initial anchor or worker verification")
			}
			for _, failure := range []error{rpcError{}, errors.New("timeout")} {
				f.failures[tag] = failure
				head, err := r.Finalized(ctx)
				if err != nil || head != nil {
					t.Fatalf("expected ordinary fallback, got %v %v", head, err)
				}
				r.FinishStep(nil)
				if r.Health(time.Minute) != ErrIndexUnavailable || store.block.Number != 6 {
					t.Fatal("stale anchor authorized compact reads or was overwritten")
				}
				delete(f.failures, tag)
				f.failures["safe"] = rpcError{}
				r.FinishStep(r.Check(ctx))
				if err := r.Health(time.Minute); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestLiveVerificationCannotPublishOrReopenCompactReads(t *testing.T) {
	r, f, store := testReader()
	v := LiveVerifier{Reader: r}
	ctx := context.Background()
	if got := v.Read(ctx); got.Finalized.Block == nil || got.Finalized.Block.Number != 6 || store.block != nil {
		t.Fatalf("unexpected probe or persisted anchor: %+v %+v", got, store.block)
	}
	r.FinishStep(r.Check(ctx))
	if store.block == nil || r.Health(time.Minute) != nil {
		t.Fatal("no worker publication")
	}
	if err := r.Check(ctx); err != nil {
		t.Fatal(err)
	}
	f.headers["finalized"] = f.headers["0x5"]
	if got := v.Read(ctx); got.Finalized.Status != "unavailable" {
		t.Fatal(got)
	}
	r.FinishStep(nil) // an older in-flight result must not restore service
	f.headers["finalized"] = f.headers["0x6"]
	if got := v.Read(ctx); got.Finalized.Block == nil || r.Health(time.Minute) != ErrIndexUnavailable {
		t.Fatal("live verification reopened compact reads")
	}
	r.FinishStep(r.Check(ctx))
	if err := r.Health(time.Minute); err != nil {
		t.Fatal(err)
	}
}
