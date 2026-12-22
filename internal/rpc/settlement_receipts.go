package rpc

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

// Some upstreams retain block receipts after pruning the transaction hash index.
// Restrict this fallback to replay, where the canonical block is already known.
type settlementReceiptReader interface {
	blockReceipts(ctx context.Context, number uint64) (types.Receipts, error)
}

func (r *SettlementRPCReader) blockReceipts(ctx context.Context, number uint64) (types.Receipts, error) {
	var receipts types.Receipts
	err := r.Client.Client().CallContext(ctx, &receipts, "eth_getBlockReceipts", hexutil.EncodeUint64(number))
	return receipts, err
}

// Reuse only within this block on this page. Never retain results across a reorg.
type settlementBlockReceipts struct {
	reader SettlementReader
	block  *types.Block
	all    types.Receipts
}

func (b *settlementBlockReceipts) at(ctx context.Context, index int) (*types.Receipt, error) {
	if b.all != nil {
		return b.all[index], nil
	}
	receipt, err := b.reader.TransactionReceipt(ctx, b.block.Transactions()[index].Hash())
	if err != nil && !errors.Is(err, ethereum.NotFound) {
		return nil, err
	}
	if err == nil && receipt != nil {
		return receipt, nil
	}
	source, ok := b.reader.(settlementReceiptReader)
	if !ok {
		return nil, ethereum.NotFound
	}
	all, err := source.blockReceipts(ctx, b.block.NumberU64())
	if err != nil {
		return nil, err
	}
	if err := verifySettlementReceipts(b.block, all); err != nil {
		return nil, err
	}
	b.all = all
	return all[index], nil
}

func verifySettlementReceipts(block *types.Block, receipts types.Receipts) error {
	transactions := block.Transactions()
	if len(receipts) != len(transactions) {
		return errors.New("incomplete settlement block receipts")
	}
	// The receipt trie commits to cumulative gas but not per-transaction gas,
	// the transaction hash or RPC locations. Verify those before using any sibling.
	var logIndex uint
	var cumulative uint64
	for i, receipt := range receipts {
		tx := transactions[i]
		if receipt == nil || tx == nil || receipt.BlockNumber == nil || receipt.BlockNumber.Cmp(block.Number()) != 0 ||
			receipt.BlockHash != block.Hash() || receipt.TransactionIndex != uint(i) || receipt.TxHash != tx.Hash() ||
			receipt.Type != tx.Type() || receipt.Status > 1 || len(receipt.PostState) != 0 {
			return errors.New("invalid settlement block receipt")
		}
		if receipt.CumulativeGasUsed < cumulative || receipt.CumulativeGasUsed-cumulative != receipt.GasUsed {
			return errors.New("invalid settlement receipt gas usage")
		}
		cumulative = receipt.CumulativeGasUsed
		for _, log := range receipt.Logs {
			if log == nil || log.Removed || log.BlockNumber != block.NumberU64() || log.BlockHash != block.Hash() ||
				log.TxHash != receipt.TxHash || log.TxIndex != uint(i) || log.Index != logIndex {
				return errors.New("invalid settlement block receipt log")
			}
			logIndex++
		}
	}
	if cumulative != block.GasUsed() {
		return errors.New("settlement block gas usage mismatch")
	}
	if types.DeriveSha(transactions, trie.NewStackTrie(nil)) != block.TxHash() ||
		types.DeriveSha(receipts, trie.NewStackTrie(nil)) != block.ReceiptHash() {
		return errors.New("settlement block transaction or receipt root mismatch")
	}
	return nil
}
