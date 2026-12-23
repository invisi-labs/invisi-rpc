package rpc

import (
	"context"
	"encoding/json"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-rpc/internal/indexer"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	"github.com/invisi-labs/invisi-rpc/internal/protocol"
	"github.com/invisi-labs/invisi-rpc/internal/storage"
	sdkcontracts "github.com/invisi-labs/invisi-sdk-go/protocol/contracts"
)

// A legitimate fee-free pre-revoke must advance the canonical prefix and remain
// publicly queryable even though there can never have been a zero-token grant.
func TestZeroTokenPreRevokeIndexesAndRemainsTerminal(t *testing.T) {
	ctx := context.Background()
	chain, dep, _ := routerCoreBoundary(t, "direct-erc20", 10, common.Hash{})
	owner := common.HexToAddress("0x123")
	contract, err := sdkcontracts.InvisiCoreMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	event := contract.Events["CreditRevoked"]
	data, err := event.Inputs.NonIndexed().Pack(common.Address{}, new(big.Int))
	if err != nil {
		t.Fatal(err)
	}
	chain.logs = []types.Log{{Address: dep.Protocol, Topics: []common.Hash{event.ID, common.BytesToHash(owner.Bytes()), {}, common.BigToHash(big.NewInt(1))}, Data: data, BlockNumber: 10, BlockHash: chain.block.Hash(), TxHash: chain.tx.Hash()}}
	db, err := storage.OpenSQLite(ctx, filepath.Join(t.TempDir(), "zero-token.db"), dep)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	decoder, err := protocol.NewDeploymentDecoder(dep)
	if err != nil {
		t.Fatal(err)
	}
	ix := &indexer.Indexer{Chain: chain, Store: db, Decoder: decoder, Deployment: dep}
	if progress, err := ix.Step(ctx); err != nil || !progress {
		t.Fatalf("pre-revoke stalled indexing: %v %v", progress, err)
	}
	head, err := db.Checkpoint(ctx)
	if err != nil || head == nil || head.Number != 10 || head.Hash != chain.block.Hash() {
		t.Fatalf("checkpoint: %+v %v", head, err)
	}
	api := &API{Store: db, Deployment: dep}
	h, err := HTTPHandler(api)
	if err != nil {
		t.Fatal(err)
	}
	response := call(t, h, "invisi_getCreditStatus", []any{owner, common.Address{}, "1", 10}, "")
	if response.Error != nil {
		t.Fatalf("zero-token status unavailable: %+v", response.Error)
	}
	status, err := api.GetCreditStatus(ctx, owner, common.Address{}, "1", 10)
	if err != nil || status.Status != 2 {
		t.Fatalf("pre-revoke status: %+v %v", status, err)
	}
	events, err := api.GetCreditTransitions(ctx, Range{FromBlock: 10, ToBlock: 10, BlockHash: chain.block.Hash()})
	if err != nil || len(events) != 1 || events[0].Name != "CreditRevoked" {
		t.Fatalf("revocation events: %+v %v", events, err)
	}
	// Compact public discovery must include revocations even when no Note
	// changes exist. The checkpoint alone cannot authorize coverage.
	request := EventsRequest{FromBlock: 10, ToBlock: 10, BlockHash: head.Hash, Direction: "forward"}
	before := call(t, h, "invisi_getEvents", []any{request}, "")
	if before.Error == nil || before.Error.Code != -32101 {
		t.Fatalf("unfinalized range: %s %+v", before.Result, before.Error)
	}
	if err := db.SaveFinalizedAnchorAt(ctx, *head, head); err != nil {
		t.Fatal(err)
	}
	wrong := request
	wrong.BlockHash = common.HexToHash("dead")
	if bad := call(t, h, "invisi_getEvents", []any{wrong}, ""); bad.Error == nil || bad.Error.Code != -32102 {
		t.Fatalf("wrong interval hash: %s %+v", bad.Result, bad.Error)
	}
	reply := call(t, h, "invisi_getEvents", []any{request}, "")
	var page EventsPage
	if reply.Error != nil || json.Unmarshal(reply.Result, &page) != nil || len(page.Blocks) != 1 || page.NextCursor != nil ||
		page.Covered == nil || page.Covered.From != 10 || page.Covered.Through != 10 || page.Covered.EndHash != head.Hash {
		t.Fatalf("compact revocation page: %s %+v", reply.Result, reply.Error)
	}
	var block struct {
		Height       uint64
		Transactions []struct {
			TxHash  common.Hash
			Changes []struct {
				Name    string
				Emitter common.Address
				Args    struct {
					Owner              common.Address
					GrantID, FeeAmount string
				}
			}
		}
	}
	if err := json.Unmarshal(page.Blocks[0], &block); err != nil || block.Height != 10 || len(block.Transactions) != 1 ||
		block.Transactions[0].TxHash != chain.tx.Hash() || len(block.Transactions[0].Changes) != 1 {
		t.Fatalf("compact transaction: %s %v", page.Blocks[0], err)
	}
	change := block.Transactions[0].Changes[0]
	if change.Name != "CreditRevoked" || change.Emitter != dep.Protocol || change.Args.Owner != owner || change.Args.GrantID != "1" || change.Args.FeeAmount != "0" {
		t.Fatalf("compact change: %+v", change)
	}
	if _, err := api.GetCreditStatus(ctx, common.Address{}, common.Address{}, "1", 10); err == nil {
		t.Fatal("accepted zero owner")
	}
	// The indexed disabled ID remains terminal, and failed replay is atomic.
	nextBlock := model.Block{Number: 11, ParentHash: head.Hash, Hash: common.HexToHash("11")}
	repeated := chain.logs[0]
	repeated.BlockNumber, repeated.BlockHash, repeated.TxHash = nextBlock.Number, nextBlock.Hash, common.HexToHash("0xf")
	next := decodeRPCBatch(t, dep, nextBlock, []types.Log{repeated})
	if err := db.Apply(ctx, next); err == nil {
		t.Fatal("accepted repeated revocation")
	}
	after, err := db.Checkpoint(ctx)
	if err != nil || after.Number != 10 {
		t.Fatalf("invalid replay advanced checkpoint: %+v %v", after, err)
	}
}
