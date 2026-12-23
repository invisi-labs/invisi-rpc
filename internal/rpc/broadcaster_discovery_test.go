package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	"github.com/invisi-labs/invisi-rpc/internal/storage"
)

func TestBroadcasterDiscoveryPagesUseCanonicalAnchor(t *testing.T) {
	ctx := context.Background()
	dep := model.Deployment{ChainID: "97", Protocol: common.HexToAddress("0x1"), FromBlock: 8, BroadcasterRegistry: &model.ContractDeployment{Address: common.HexToAddress("0x2"), RuntimeCodeHash: common.HexToHash("0x3"), FromBlock: 8}}
	store, err := storage.OpenSQLite(ctx, filepath.Join(t.TempDir(), "discovery.db"), dep)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	a, err := New(store, dep, "1")
	if err != nil {
		t.Fatal(err)
	}
	h, err := HTTPHandler(a)
	if err != nil {
		t.Fatal(err)
	}
	if r := call(t, h, "invisi_getBroadcasters", []any{map[string]any{}}, ""); r.Error == nil {
		t.Fatal("claimed complete empty index before first registry block")
	}
	first := common.HexToAddress("0x10")
	second := common.HexToAddress("0x20")
	raw, err := os.ReadFile("../protocol/BroadcasterRegistry.abi")
	if err != nil {
		t.Fatal(err)
	}
	registry, err := abi.JSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	eventLog := func(block model.Block, index uint, name string, operator common.Address, values ...any) types.Log {
		t.Helper()
		event := registry.Events[name]
		data, err := event.Inputs.NonIndexed().Pack(values...)
		if err != nil {
			t.Fatal(err)
		}
		return types.Log{Address: dep.BroadcasterRegistry.Address, Topics: []common.Hash{event.ID, common.BytesToHash(operator[:])},
			BlockNumber: block.Number, BlockHash: block.Hash, Index: index, TxIndex: index - 1,
			TxHash: common.BigToHash(new(big.Int).SetUint64(block.Number*10 + uint64(index))), Data: data}
	}
	block := model.Block{Number: 8, Hash: common.HexToHash("0x8"), Timestamp: 100}
	b := decodeRPCBatch(t, dep, block, []types.Log{
		eventLog(block, 1, "BroadcasterSet", first, "https://first.example", "", first, first),
		eventLog(block, 2, "BroadcasterSet", second, "https://second.example", "", second, second),
	})
	if err = store.Apply(ctx, b); err != nil {
		t.Fatal(err)
	}
	r := call(t, h, "invisi_getBroadcasters", []any{map[string]any{"enabled": true, "limit": 1}}, "")
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	var page model.BroadcasterPage
	if err = json.Unmarshal(r.Result, &page); err != nil {
		t.Fatal(err)
	}
	if page.Next == nil || *page.Next != first || len(page.Broadcasters) != 1 || page.Broadcasters[0].Block != b.Block {
		t.Fatalf("wrong first page %+v", page)
	}
	block = model.Block{Number: 9, Hash: common.HexToHash("0x9"), ParentHash: b.Block.Hash, Timestamp: 101}
	next := decodeRPCBatch(t, dep, block, []types.Log{eventLog(block, 1, "AvailabilitySet", second, false)})
	if err = store.Apply(ctx, next); err != nil {
		t.Fatal(err)
	}
	// Continuing an anchored page must not skip a service disabled in a newer block.
	r = call(t, h, "invisi_getBroadcasters", []any{map[string]any{"enabled": true, "limit": 1, "after": page.Next, "block": page.Block}}, "")
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	if err = json.Unmarshal(r.Result, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Broadcasters) != 1 || page.Broadcasters[0].Operator != second || !page.Broadcasters[0].Enabled || page.Block != b.Block {
		t.Fatalf("mixed pages across indexed heads %+v", page)
	}
	if err = store.Rollback(ctx, 8); err != nil {
		t.Fatal(err)
	}
	stale := next.Block
	if r = call(t, h, "invisi_getBroadcasters", []any{map[string]any{"block": stale}}, ""); r.Error == nil {
		t.Fatal("accepted orphaned cursor anchor")
	}
	a.Deployment.BroadcasterRegistry = nil
	if _, err = a.GetBroadcasters(ctx, model.BroadcasterQuery{}); err == nil {
		t.Fatal("API ignored missing configured registry")
	}
}
