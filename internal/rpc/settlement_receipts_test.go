package rpc

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

func TestSettlementRecoversPrunedReceiptsPerBlock(t *testing.T) {
	a, calls := nativeSettlementFixture(t, "pruned", 3, 2)
	first, err := a.GetSettlementOperations(context.Background(), OperationsQuery{Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Operations) != 4 || first.Operations[0].BlockNumber != "10" || first.Operations[3].BlockNumber != "11" || first.NextCursor == "" {
		t.Fatalf("incorrect first page: %+v", first)
	}
	// Native batch, one miss and one receipt bundle per block, then fresh anchor.
	if calls.Load() != 6 {
		t.Fatalf("expected 6 native requests, got %d", calls.Load())
	}
	last, err := a.GetSettlementOperations(context.Background(), OperationsQuery{Limit: 4, Cursor: first.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(last.Operations) != 1 || last.Operations[0].BlockNumber != "11" || last.Operations[0].TxHash == first.Operations[3].TxHash || last.NextCursor != "" {
		t.Fatalf("incorrect continuation: %+v", last)
	}
	if calls.Load() != 10 {
		t.Fatalf("expected fresh block evidence on continuation, got %d requests", calls.Load())
	}
}

func TestSettlementReceiptFailureDoesNotSkipOrMask(t *testing.T) {
	for _, fault := range []string{"missing-receipts", "receipt-error"} {
		t.Run(fault, func(t *testing.T) {
			a, _ := nativeSettlementFixture(t, fault)
			if _, err := a.GetSettlementOperations(context.Background(), OperationsQuery{Limit: 10}); err == nil {
				t.Fatalf("%s returned a successful page", fault)
			}
		})
	}
}

func TestSettlementRejectsInvalidBlockReceipts(t *testing.T) {
	txs := types.Transactions{
		types.NewTx(&types.LegacyTx{Nonce: 1}),
		types.NewTx(&types.LegacyTx{Nonce: 2}),
	}
	seal := func(rs types.Receipts, gas uint64) *types.Block {
		header := &types.Header{
			Number:      big.NewInt(10),
			GasUsed:     gas,
			TxHash:      types.DeriveSha(txs, trie.NewStackTrie(nil)),
			ReceiptHash: types.DeriveSha(rs, trie.NewStackTrie(nil)),
		}
		b := types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: txs})
		rs[0].BlockHash, rs[1].BlockHash, rs[1].Logs[0].BlockHash = b.Hash(), b.Hash(), b.Hash()
		return b
	}
	build := func() (*types.Block, types.Receipts) {
		rs := types.Receipts{
			{TxHash: txs[0].Hash(), BlockNumber: big.NewInt(10), Status: 1, GasUsed: 21000, CumulativeGasUsed: 21000},
			{TxHash: txs[1].Hash(), BlockNumber: big.NewInt(10), TransactionIndex: 1, Status: 1,
				GasUsed: 30000, CumulativeGasUsed: 51000,
				Logs: []*types.Log{{BlockNumber: 10, TxHash: txs[1].Hash(), TxIndex: 1}}},
		}
		return seal(rs, 51000), rs
	}
	if err := verifySettlementReceipts(build()); err != nil {
		t.Fatal(err)
	}
	for name, tamper := range map[string]func(types.Receipts){
		"missing sibling":  func(rs types.Receipts) { rs[1] = nil },
		"wrong hash":       func(rs types.Receipts) { rs[1].BlockHash = common.Hash{} },
		"wrong height":     func(rs types.Receipts) { rs[1].BlockNumber = big.NewInt(9) },
		"wrong tx":         func(rs types.Receipts) { rs[1].TxHash = rs[0].TxHash },
		"wrong position":   func(rs types.Receipts) { rs[1].TransactionIndex = 0 },
		"wrong gas":        func(rs types.Receipts) { rs[1].GasUsed++ },
		"invalid status":   func(rs types.Receipts) { rs[1].Status = 2 },
		"wrong root":       func(rs types.Receipts) { rs[1].Status = 0 },
		"missing log":      func(rs types.Receipts) { rs[1].Logs[0] = nil },
		"removed log":      func(rs types.Receipts) { rs[1].Logs[0].Removed = true },
		"wrong log index":  func(rs types.Receipts) { rs[1].Logs[0].Index = 1 },
		"wrong log origin": func(rs types.Receipts) { rs[1].Logs[0].TxIndex = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			block, rs := build()
			tamper(rs)
			if err := verifySettlementReceipts(block, rs); err == nil {
				t.Fatal("tampered evidence accepted")
			}
		})
	}
	// Recompute both roots and the block hash so the gas checks stand alone.
	t.Run("wrong header gas", func(t *testing.T) {
		block, rs := build()
		if err := verifySettlementReceipts(seal(rs, block.GasUsed()+1), rs); err == nil {
			t.Fatal("receipt gas total differs from header")
		}
	})
	t.Run("decreasing cumulative gas", func(t *testing.T) {
		_, rs := build()
		rs[1].CumulativeGasUsed = rs[0].CumulativeGasUsed - 1
		rs[1].GasUsed = ^uint64(0) // A naive unsigned difference would match.
		if err := verifySettlementReceipts(seal(rs, rs[1].CumulativeGasUsed), rs); err == nil {
			t.Fatal("gas underflow accepted")
		}
	})
	block, rs := build()
	if err := verifySettlementReceipts(block, rs[:1]); err == nil {
		t.Fatal("truncated block accepted")
	}
}
