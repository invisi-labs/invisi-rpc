package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	apirpc "github.com/invisi-labs/invisi-rpc/internal/rpc"
)

// Regress only after the indexer has sampled healthy heads and begun indexing
// the next block. The hash of the accepted block remains canonical.
type compactChainFixture struct {
	*finalityFixture
	regressOnLogs atomic.Bool
	behind        atomic.Bool
	finalizeTip   atomic.Bool
}

func (f *compactChainFixture) GetLogs(ctx context.Context, query map[string]any) ([]types.Log, error) {
	if f.regressOnLogs.Swap(false) {
		f.behind.Store(true)
	}
	return f.chainRPCFixture.GetLogs(ctx, query)
}

func (f *compactChainFixture) GetBlockByNumber(ctx context.Context, tag string, full bool) (*types.Header, error) {
	if tag == "finalized" && f.behind.Load() {
		tag = "0x9"
	}
	if (tag == "safe" || tag == "finalized") && f.finalizeTip.Load() {
		tag = "latest"
	}
	return f.finalityFixture.GetBlockByNumber(ctx, tag, full)
}

func TestCompactReadsUseIndexerFinality(t *testing.T) {
	ctx := context.Background()
	base := &chainRPCFixture{latest: 10}
	f := &compactChainFixture{finalityFixture: &finalityFixture{chainRPCFixture: base}}
	server := gethrpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", f); err != nil {
		t.Fatal(err)
	}
	var upstreamCalls atomic.Int64
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	var cancelOnCall atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if cancelOnCall.Swap(false) {
			cancel()
			return
		}
		server.ServeHTTP(w, r)
	}))
	defer upstream.Close()
	cfg := serviceConfig(t)
	cfg.ChainRPC = upstream.URL
	runtime, err := initializeChain(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.client.Close()
	defer runtime.store.Close()
	// The first step indexes height 10. A caught-up step accepts the anchor.
	if _, err = runtime.indexer.Step(ctx); err != nil {
		t.Fatal(err)
	}
	anchor, err := runtime.store.FinalizedAnchor(ctx)
	if err != nil || anchor == nil || anchor.Number != 10 {
		t.Fatalf("missing initial anchor %v: %v", anchor, err)
	}
	service := httptest.NewServer(runtime.handler)
	defer service.Close()
	client, err := gethrpc.DialHTTP(service.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	query := apirpc.EventsRequest{FromBlock: 10, ToBlock: 10, BlockHash: anchor.Hash, Direction: "forward"}
	checkEvents := func(query apirpc.EventsRequest, ready bool) {
		t.Helper()
		before := upstreamCalls.Load()
		var page apirpc.EventsPage
		err := client.Call(&page, "invisi_getEvents", query)
		if ready {
			covered := compact.Covered{From: query.FromBlock, Through: query.ToBlock, EndHash: query.BlockHash}
			if err != nil || page.Covered == nil || *page.Covered != covered || page.Blocks == nil || len(page.Blocks) != 0 || page.NextCursor != nil {
				t.Fatalf("expected empty indexed page at %d, got %+v: %v", query.ToBlock, page, err)
			}
		} else {
			var rpcErr gethrpc.Error
			if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != -32101 {
				t.Fatalf("expected history unavailable at %d, got %+v: %v", query.ToBlock, page, err)
			}
		}
		if n := upstreamCalls.Load() - before; n != 0 {
			t.Errorf("invisi_getEvents made %d upstream calls", n)
		}
	}
	// Check a partial range and a range beyond the index over real HTTP.
	checkAuto := func(from uint64, end *model.Block) {
		t.Helper()
		before := upstreamCalls.Load()
		for _, direction := range []string{"forward", "backward"} {
			req := apirpc.EventsRequest{FromBlock: from, ToBlock: 1_000_009, Direction: direction}
			var page apirpc.EventsPage
			err := client.Call(&page, "invisi_getEvents", req)
			if err != nil || page.NextCursor != nil || page.Blocks == nil || len(page.Blocks) != 0 {
				t.Fatalf("unexpected %s automatic response: %+v, %v", direction, page, err)
			}
			if end == nil {
				if page.Covered != nil {
					t.Fatalf("claimed coverage while waiting: %+v", page.Covered)
				}
			} else if page.Covered == nil || *page.Covered != (compact.Covered{From: from, Through: end.Number, EndHash: end.Hash}) {
				t.Fatalf("bad %s automatic coverage: %+v expected end %+v", direction, page.Covered, end)
			}
		}
		if n := upstreamCalls.Load() - before; n != 0 {
			t.Errorf("automatic pages made %d upstream calls", n)
		}
	}
	checkStatus := func(indexed uint64, finalized *model.Block) {
		t.Helper()
		before := upstreamCalls.Load()
		var status apirpc.Status
		if err := client.Call(&status, "invisi_getStatus"); err != nil {
			t.Fatal(err)
		}
		if status.IndexedHead == nil || status.IndexedHead.Number != indexed {
			t.Fatalf("unexpected indexed head %+v, want %d", status.IndexedHead, indexed)
		}
		if upstreamCalls.Load() == before {
			t.Error("invisi_getStatus did not sample native finality")
		}
		head := status.Finality.Finalized
		if finalized != nil {
			if head.Status != "available" || head.Block == nil || *head.Block != *finalized {
				t.Fatalf("expected finalized height %d, got %+v", finalized.Number, head)
			}
		} else if head.Status != "unavailable" || head.Block != nil {
			t.Fatalf("unexpected confirmation during regression: %+v", head)
		}
	}
	checkEvents(query, true)
	checkStatus(10, anchor)

	// Cancel an in-flight status sample. The worker's last successful
	// verification must remain valid for the next events request.
	cancelOnCall.Store(true)
	req := httptest.NewRequestWithContext(cancelled, http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"invisi_getStatus","params":[]}`))
	req.Header.Set("Content-Type", "application/json")
	runtime.handler.ServeHTTP(httptest.NewRecorder(), req)
	if cancelled.Err() == nil {
		t.Fatal("status did not reach upstream")
	}
	checkEvents(query, true)

	f.advanceTo.Store(11)
	f.regressOnLogs.Store(true)
	if progress, err := runtime.indexer.Step(ctx); err == nil || progress || !f.behind.Load() {
		t.Fatalf("failed to reject block 11 at publication: %v, %v", progress, err)
	}
	checkEvents(query, false)
	checkEvents(apirpc.EventsRequest{FromBlock: 11, ToBlock: 12, Direction: "forward"}, false)
	checkStatus(10, nil)
	f.behind.Store(false)
	checkStatus(10, anchor)
	checkEvents(query, false) // A successful status sample cannot restart the worker.
	if progress, err := runtime.indexer.Step(ctx); err != nil || !progress {
		t.Fatalf("failed to resume after upstream recovery: %v, %v", progress, err)
	}
	checkEvents(query, true)
	checkStatus(11, anchor)

	// The tip is readable before finalization. Neither querying the tip nor
	// observing a new native head may advance the durable finalized anchor.
	tip, err := runtime.store.Checkpoint(ctx)
	if err != nil || tip == nil || tip.Number != 11 {
		t.Fatalf("missing tip: %+v %v", tip, err)
	}
	next := apirpc.EventsRequest{FromBlock: 10, ToBlock: 11, BlockHash: tip.Hash, Direction: "forward"}
	checkEvents(next, true)
	checkEvents(query, true)
	checkAuto(10, tip)
	checkAuto(11, tip)
	checkAuto(12, nil)
	f.finalizeTip.Store(true)
	checkStatus(11, tip)
	if saved, err := runtime.store.FinalizedAnchor(ctx); err != nil || saved == nil || *saved != *anchor {
		t.Fatalf("query changed the finalized anchor: %+v, %v", saved, err)
	}
	if progress, err := runtime.indexer.Step(ctx); err != nil || progress {
		t.Fatalf("expected successful idle poll: %v, %v", progress, err)
	}
	checkEvents(next, true)
	checkAuto(11, tip)
	if saved, err := runtime.store.FinalizedAnchor(ctx); err != nil || saved == nil || *saved != *tip {
		t.Fatalf("idle poll did not accept the finalized tip: %+v, %v", saved, err)
	}
}

func TestRejectedReplacementCannotFenceActiveIndex(t *testing.T) {
	ctx := context.Background()
	f := &finalityFixture{chainRPCFixture: &chainRPCFixture{latest: 10}}
	server := gethrpc.NewServer()
	defer server.Stop()
	if err := server.RegisterName("eth", f); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(server)
	defer upstream.Close()
	cfg := serviceConfig(t)
	cfg.ChainRPC = upstream.URL
	active, err := initializeChain(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRuntime(active)
	if _, err := active.indexer.Step(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := active.store.FinalizedAnchor(ctx)
	if err != nil || before == nil {
		t.Fatal(before, err)
	}
	for _, id := range []int64{31338, 31337} {
		other := &finalityFixture{chainRPCFixture: &chainRPCFixture{latest: 10, chainID: id}}
		other.fork.Store(true)
		srv := gethrpc.NewServer()
		defer srv.Stop()
		if err := srv.RegisterName("eth", other); err != nil {
			t.Fatal(err)
		}
		node := httptest.NewServer(srv)
		defer node.Close()
		cfg.ChainRPC = node.URL
		if replacement, err := prepareChain(ctx, cfg, false); err == nil {
			closeRuntime(replacement)
			t.Fatal("accepted incompatible replacement")
		}
		if fenced, err := active.store.FinalityConflict(ctx); err != nil || fenced {
			t.Fatal("candidate fenced active deployment", id, err)
		}
		if _, err := active.indexer.Step(ctx); err != nil {
			t.Fatal(err)
		}
		if after, err := active.store.FinalizedAnchor(ctx); err != nil || after == nil || *after != *before {
			t.Fatal("active anchor changed", after, err)
		}
	}
}
