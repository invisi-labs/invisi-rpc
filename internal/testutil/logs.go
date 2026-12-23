// Package testutil builds fixtures for tests in internal/* packages.
package testutil

import (
	"bytes"
	"encoding/json"
	"math/big"
	"os"
	"sync"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	"github.com/invisi-labs/invisi-sdk-go/protocol/contracts"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

var broadcasterABI = sync.OnceValue(func() abi.ABI {
	raw := must(os.ReadFile("../protocol/BroadcasterRegistry.abi"))
	return must(abi.JSON(bytes.NewReader(raw)))
})

// WithSourceLogs supplies ABI-valid logs for tests of individual projections.
// Fixture-only defaults fill fields omitted by the projection under test.
// Tests of receipt correlation use the full decoder and complete receipts.
func WithSourceLogs(b model.Batch, emitter common.Address) model.Batch {
	b.Logs = nil
	emit := func(index uint, e abi.Event, topics []common.Hash, args ...any) {
		data := must(e.Inputs.NonIndexed().Pack(args...))
		b.Logs = append(b.Logs, types.Log{Address: emitter, BlockNumber: b.Block.Number, BlockHash: b.Block.Hash,
			TxHash: b.Block.Hash, Index: index, Topics: append([]common.Hash{e.ID}, topics...), Data: append([]byte{}, data...)})
	}
	for _, v := range b.Registrations {
		event := must(contracts.InvisiAddressRegistryMetaData.GetAbi()).Events["ReceivingKeysSet"]
		emit(v.LogIndex, event, []common.Hash{common.BytesToHash(v.WalletIdentity[:])}, []byte(v.ViewingPublicKey), v.ClueKey, v.Nonce)
	}
	for _, v := range b.Broadcasters {
		events := broadcasterABI().Events
		topics := []common.Hash{common.BytesToHash(v.Operator[:])}
		if v.Enabled != nil {
			emit(v.LogIndex, events["AvailabilitySet"], topics, *v.Enabled)
		} else {
			emit(v.LogIndex, events["BroadcasterSet"], topics, v.Endpoint, v.MetadataURI, v.QuoteSigner, v.FeeRecipient)
		}
	}
	if len(b.Logs) > 0 {
		return b
	}
	core := must(contracts.InvisiCoreMetaData.GetAbi()).Events
	tree := func(id uint64) common.Hash { return common.BigToHash(new(big.Int).SetUint64(id)) }
	for _, id := range b.CreatedTrees {
		emit(uint(len(b.Logs)), core["TreeCreated"], []common.Hash{tree(id)})
	}
	for _, v := range b.Insertions {
		emit(uint(len(b.Logs)), core["CommitmentsInserted"], []common.Hash{tree(v.TreeID)}, v.Start, v.Commitments)
	}
	if len(b.Nullifiers) > 0 {
		emit(uint(len(b.Logs)), core["NoteStateTransition"], []common.Hash{b.Block.Hash}, []contracts.IInvisiCoreInputSource{{TreeId: big.NewInt(1), MerkleRoot: b.Block.Hash}}, b.Nullifiers)
	}
	base := uint(len(b.Logs))
	for _, v := range b.Events {
		index := base + v.LogIndex
		switch v.Name {
		case "CreditCreated", "CreditRevoked":
			var grant struct {
				Token, Owner common.Address
				GrantID      string
			}
			if err := json.Unmarshal(v.Data, &grant); err != nil {
				panic(err)
			}
			id, ok := new(big.Int).SetString(grant.GrantID, 10)
			if !ok {
				panic("invalid grant fixture")
			}
			token, owner := common.BytesToHash(grant.Token[:]), common.BytesToHash(grant.Owner[:])
			if v.Name == "CreditRevoked" {
				emit(index, core[v.Name], []common.Hash{owner, token, common.BigToHash(id)}, common.Address{}, new(big.Int))
				continue
			}
			state := model.CreditState{TreeID: 1, Commitment: b.Block.Hash}
			if len(b.CreditStates) > 0 {
				state = b.CreditStates[0]
			}
			deliveries := []contracts.IInvisiCoreDelivery{{Ciphertext: []byte{1}}, {Ciphertext: []byte{2}}}
			emit(index, core[v.Name], []common.Hash{token, owner, tree(state.TreeID)}, id, state.Commitment, state.LeafIndex, deliveries, big.NewInt(99), common.Address{}, new(big.Int))
		case "CreditDraw":
			emit(index, core[v.Name], []common.Hash{{}, tree(1), b.Block.Hash}, uint32(0), big.NewInt(1), big.NewInt(99), common.Address{}, new(big.Int), contracts.IInvisiCoreDelivery{Ciphertext: []byte{1}})
		}
	}
	return b
}
