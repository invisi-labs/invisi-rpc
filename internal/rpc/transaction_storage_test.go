package rpc

import (
	"context"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-rpc/internal/merkle"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	"github.com/invisi-labs/invisi-rpc/internal/protocol"
	"github.com/invisi-labs/invisi-rpc/internal/storage"
	"github.com/invisi-labs/invisi-sdk-go/protocol/contracts"
)

// Index an earlier grant and its subsequent draw in one block. The second
// transaction emits one new Note and one successor Credit with two deliveries.
// The fixtures exercise the same raw log decoder used by the live index.
func creditDrawBatch(t *testing.T, dep model.Deployment, block model.Block, tx common.Hash) model.Batch {
	t.Helper()
	contract, err := contracts.InvisiCoreMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	var logs []types.Log
	origin := common.HexToHash("0x100")
	emit := func(hash common.Hash, index uint, name string, topics []common.Hash, values ...any) {
		t.Helper()
		event := contract.Events[name]
		data, err := event.Inputs.NonIndexed().Pack(values...)
		if err != nil {
			t.Fatal(err)
		}
		logs = append(logs, types.Log{Address: dep.Protocol, BlockNumber: block.Number, BlockHash: block.Hash, TxHash: hash,
			TxIndex: index, Index: uint(len(logs)), Topics: append([]common.Hash{event.ID}, topics...), Data: append([]byte{}, data...)})
	}
	owner, token := common.HexToAddress("1"), common.HexToAddress("2")
	tree, initial := common.HexToHash("1"), common.HexToHash("2")
	note, state := common.HexToHash("3"), common.HexToHash("4")
	deliveries := []contracts.IInvisiCoreDelivery{{Ciphertext: []byte{1}}, {Ciphertext: []byte{2}}}
	emit(origin, 0, "TreeCreated", []common.Hash{tree})
	emit(origin, 0, "CommitmentsInserted", []common.Hash{tree}, uint32(0), [][32]byte{initial})
	emit(origin, 0, "CreditCreated", []common.Hash{common.BytesToHash(token[:]), common.BytesToHash(owner[:]), tree},
		big.NewInt(1), initial, uint32(0), deliveries, big.NewInt(999), common.Address{}, new(big.Int))
	emit(tx, 1, "CommitmentsInserted", []common.Hash{tree}, uint32(1), [][32]byte{state, note})
	emit(tx, 1, "CreditDraw", []common.Hash{common.BytesToHash(token[:]), tree, note},
		uint32(2), big.NewInt(7), big.NewInt(999), common.Address{}, new(big.Int), contracts.IInvisiCoreDelivery{Ciphertext: []byte{3}})
	root, _, err := merkle.Insert(0, initial, nil)
	if err != nil {
		t.Fatal(err)
	}
	draw := contracts.IInvisiCoreCreditDrawState{
		Sources:    []contracts.IInvisiCoreInputSource{{TreeId: big.NewInt(1), MerkleRoot: root}},
		Payers:     []contracts.IInvisiCoreCreditPayer{{Payer: owner, Amount: big.NewInt(7)}},
		GrantRefs:  []contracts.IInvisiCoreCreditGrantRef{{PayerIndex: new(big.Int), GrantID: big.NewInt(1)}},
		Nullifiers: [][32]byte{common.HexToHash("5")}, CreditCommitments: [][32]byte{state}, RecoveryAmounts: [][32]byte{common.HexToHash("6")},
	}
	emit(tx, 1, "CreditStateTransition", []common.Hash{tree, note}, draw, []uint32{1}, deliveries)
	return decodeRPCBatch(t, dep, block, logs)
}

func decodeRPCBatch(t *testing.T, dep model.Deployment, block model.Block, logs []types.Log) model.Batch {
	t.Helper()
	decoder, err := protocol.NewDeploymentDecoder(dep)
	if err != nil {
		t.Fatal(err)
	}
	b, err := decoder.Decode(block, logs)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTransactionUpdatesSQLiteRollback(t *testing.T) {
	api, fake, _, hash := transactionFixture(t)
	ctx := context.Background()
	// Start at the transaction's block so the fixture represents a contiguous index.
	api.Deployment.FromBlock = 10
	store, err := storage.OpenSQLite(ctx, filepath.Join(t.TempDir(), "index.sqlite"), api.Deployment)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	batch := creditDrawBatch(t, api.Deployment, fake.batch.Block, hash)
	if err = store.Apply(ctx, batch); err != nil {
		t.Fatal(err)
	}
	api.Store = store
	result, err := api.transactionUpdates(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "indexed" || len(result.Outputs) != 1 || len(result.CreditTransitions) != 1 {
		t.Fatalf("unexpected persisted updates: %+v", result)
	}
	if err = store.Rollback(ctx, 9); err != nil {
		t.Fatal(err)
	}
	result, err = api.transactionUpdates(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "pending_index" || result.Outputs != nil {
		t.Fatalf("served rolled back updates: %+v", result)
	}
}
