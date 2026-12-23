package protocol

import (
	"bytes"
	"encoding/json"
	"math"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/model"
)

func readCompactBlock(t *testing.T, part compact.Part) compactBlock {
	t.Helper()
	var block compactBlock
	if err := json.Unmarshal(part.Data, &block); err != nil {
		t.Fatal(err)
	}
	if len(part.Data) != part.Bytes || part.Oversize || part.Part != block.Part || part.Parts != block.Parts || len(block.Transactions) != part.TxCount {
		t.Fatal("compact metadata mismatch")
	}
	n := 0
	for _, tx := range block.Transactions {
		n += len(tx.Changes)
	}
	if n != part.EventCount {
		t.Fatalf("wrong event count: %d, want %d", part.EventCount, n)
	}
	return block
}

// Small ABI integers in the SDK receipt fixtures are JSON numbers. The
// compact wire format consistently uses decimal strings for every width.
func decimalArgs(value any) any {
	switch v := value.(type) {
	case json.Number:
		return v.String()
	case map[string]any:
		for key, element := range v {
			v[key] = decimalArgs(element)
		}
	case []any:
		for i, element := range v {
			v[i] = decimalArgs(element)
		}
	}
	return value
}

// Compare every argument, including nested Credit deliveries and encrypted
// Note outputs, with the independent SDK receipt decoder.
func assertCompactReceipt(t *testing.T, address common.Address, batch model.Batch) {
	t.Helper()
	if len(batch.Logs) == 0 {
		t.Fatal("missing original receipt logs")
	}
	log := batch.Logs[0]
	batch.Block = model.Block{Number: log.BlockNumber, Hash: log.BlockHash, ParentHash: common.Hash{3}, Timestamp: 1000}
	parts, err := CompactParts(model.Deployment{Protocol: address}, batch)
	if err != nil || len(parts) != 1 || parts[0].TxCount != 1 || parts[0].EventCount != len(batch.Logs) || len(batch.Events) != len(batch.Logs) {
		t.Fatalf("incomplete compact receipt: %d parts, %d events, %d logs, %v", len(parts), len(batch.Events), len(batch.Logs), err)
	}
	block := readCompactBlock(t, parts[0])
	tx := block.Transactions[0]
	if block.Height != log.BlockNumber || block.Hash != log.BlockHash || block.ParentHash != batch.Block.ParentHash ||
		block.Timestamp != batch.Block.Timestamp || tx.Hash != log.TxHash || tx.Index != log.TxIndex {
		t.Fatal("incorrect block or transaction identity")
	}
	for i, change := range tx.Changes {
		event := batch.Events[i]
		var args map[string]any
		reader := json.NewDecoder(bytes.NewReader(event.Data))
		reader.UseNumber()
		if err := reader.Decode(&args); err != nil {
			t.Fatal(err)
		}
		if change.Index != event.LogIndex || change.Emitter != address || change.Name != event.Name || !reflect.DeepEqual(change.Args, decimalArgs(args)) {
			t.Fatalf("log %d %s: compact arguments differ from SDK receipt", change.Index, event.Name)
		}
	}
}

func TestCompactPartsPublicChanges(t *testing.T) {
	d, dep, broadcast := broadcasterFixture(t)
	dep.Registry = &model.ContractDeployment{Address: common.HexToAddress("0x03"), FromBlock: 10}
	event := d.registry.Events["ReceivingKeysSet"]
	keys, err := event.Inputs.NonIndexed().Pack([]byte{0, 1}, [32]byte{1}, uint64(math.MaxUint64))
	if err != nil {
		t.Fatal(err)
	}
	registration := types.Log{Address: dep.Registry.Address, Topics: []common.Hash{event.ID, common.HexToHash("0x1234")}, Data: keys, Index: 5}
	domain := types.Log{Address: dep.Registry.Address, Topics: []common.Hash{d.registry.Events["EIP712DomainChanged"].ID}, Index: 7}
	_, makeLog := fixture(t)
	grantID := new(big.Int).Lsh(big.NewInt(1), 100)
	revoke := makeLog("CreditRevoked", 11, common.Hash{2}, []any{common.Address{1}, common.Address{2}, grantID}, common.Address{3}, big.NewInt(3))
	revoke.Address = dep.Protocol
	block := model.Block{Number: 10, Hash: common.Hash{1}}
	batch := model.Batch{Block: block, Logs: []types.Log{revoke, registration, broadcast, domain}}
	for i := range batch.Logs {
		l := &batch.Logs[i]
		l.BlockHash, l.BlockNumber = block.Hash, block.Number
		if l.Index == 11 {
			l.TxIndex = 9
		} else {
			l.TxHash, l.TxIndex = common.Hash{1}, 2
		}
	}
	parts, err := CompactParts(dep, batch)
	if err != nil || len(parts) != 1 || parts[0].TxCount != 2 || parts[0].EventCount != 4 {
		t.Fatalf("unexpected compact result: %d %v", len(parts), err)
	}
	if batch.Logs[0].Index != 11 {
		t.Fatal("modified source logs")
	}
	txs := readCompactBlock(t, parts[0]).Transactions
	if txs[0].Index != 2 || txs[1].Index != 9 || len(txs[0].Changes) != 3 || len(txs[1].Changes) != 1 {
		t.Fatal("incorrect transaction ordering")
	}
	changes := txs[0].Changes
	if changes[0].Index != 3 || changes[0].Args["metadataURI"] != "ipfs://metadata" ||
		changes[1].Index != 5 || changes[1].Args["nextNonce"] != "18446744073709551615" ||
		changes[1].Args["viewingPublicKey"] != "0x0001" || changes[1].Args["walletIdentity"] != registration.Topics[1].Hex() ||
		changes[2].Index != 7 || changes[2].Args == nil || len(changes[2].Args) != 0 ||
		txs[1].Changes[0].Args["grantId"] != grantID.String() {
		t.Fatalf("public ABI fields not preserved: %+v", txs)
	}
}

func TestCompactPartsRejectsMalformedLogs(t *testing.T) {
	_, makeLog := fixture(t)
	dep := model.Deployment{Protocol: common.Address{3}, FromBlock: 10}
	block := model.Block{Number: 10, Hash: common.Hash{1}}
	first := makeLog("CreditRevoked", 1, common.Hash{1}, []any{common.Address{1}, common.Address{2}, big.NewInt(1)}, common.Address{3}, big.NewInt(3))
	first.BlockNumber, first.BlockHash, first.Address, first.TxIndex = block.Number, block.Hash, dep.Protocol, 2
	if parts, err := CompactParts(dep, model.Batch{Block: block}); err != nil || len(parts) != 0 {
		t.Fatal("stored an empty height")
	}
	for name, mutate := range map[string]func(*types.Log){
		"removed":           func(l *types.Log) { l.Removed = true },
		"unknown signature": func(l *types.Log) { l.Topics[0] = common.Hash{} },
		"missing signature": func(l *types.Log) { l.Topics = nil },
		"missing argument":  func(l *types.Log) { l.Topics = l.Topics[:3] },
		"uint128 overflow":  func(l *types.Log) { l.Topics[3][15] = 1 },
		"address padding":   func(l *types.Log) { l.Topics[1][0] = 1 },
		"extra data":        func(l *types.Log) { l.Data = append(l.Data, 0) },
		"wrong emitter":     func(l *types.Log) { l.Address = common.Address{5} },
		"wrong height":      func(l *types.Log) { l.BlockNumber++ },
		"wrong fork":        func(l *types.Log) { l.BlockHash = common.Hash{4} },
		"duplicate index":   func(l *types.Log) { l.Index = first.Index },
		"conflicting hash":  func(l *types.Log) { l.TxIndex = first.TxIndex },
		"conflicting index": func(l *types.Log) { l.TxHash = first.TxHash },
		"out of order":      func(l *types.Log) { l.TxIndex = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			second := first
			second.Topics = append([]common.Hash(nil), first.Topics...)
			second.Index, second.TxHash, second.TxIndex = 7, common.Hash{2}, 5
			mutate(&second)
			if got, err := CompactParts(dep, model.Batch{Block: block, Logs: []types.Log{first, second}}); err == nil || got != nil {
				t.Fatal("published a malformed batch")
			}
		})
	}
}

func TestCompactBlockLimits(t *testing.T) {
	b := compactBlock{Parts: 1}
	for i := range 12 {
		b.Transactions = append(b.Transactions, compactTransaction{Index: uint(i), Hash: common.Hash{byte(i + 1)}, Changes: []compactChange{{Index: uint(2 * i)}, {Index: uint(2*i + 1)}}})
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	whole, err := encodeCompactBlock(b, 24, len(raw), 24)
	if err != nil || len(whole) != 1 || !bytes.Equal(raw, whole[0].Data) {
		t.Fatal("split at inclusive limit")
	}
	parts, err := encodeCompactBlock(b, 24, len(raw), 3)
	if err != nil || len(parts) != 12 {
		t.Fatalf("transaction split: %d %v", len(parts), err)
	}
	limit := parts[11].Bytes
	byBytes, err := encodeCompactBlock(b, 24, limit, 9999)
	if err != nil || !reflect.DeepEqual(parts, byBytes) {
		t.Fatal("byte and count limits should cut at identical boundaries")
	}
	for i, part := range parts {
		block := readCompactBlock(t, part)
		if block.Part != i || block.Parts != 12 || !reflect.DeepEqual(block.Transactions, b.Transactions[i:i+1]) {
			t.Fatal("transaction lost, split or reordered")
		}
	}
	for _, limits := range [][2]int{{limit - 1, 9999}, {len(raw), 1}} {
		got, err := encodeCompactBlock(b, 24, limits[0], limits[1])
		want := []compact.Part{{Parts: 1, TxCount: 12, EventCount: 24, Bytes: len(raw), Oversize: true}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("oversize transaction did not block the whole height")
		}
	}
	b.Transactions[0].Changes[0].Args = map[string]any{"data": strings.Repeat("a", compact.TargetBytes)}
	large, err := encodeCompactBlock(b, 24, compact.HardBytes-compact.EnvelopeBytes, compact.MaxEvents)
	if err != nil || len(large) != 1 || large[0].Oversize || large[0].Bytes <= compact.TargetBytes {
		t.Fatal("page target should permit one intact large block")
	}
}
