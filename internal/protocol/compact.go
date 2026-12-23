package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/model"
)

type compactBlock struct {
	Height       uint64               `json:"height"`
	Hash         common.Hash          `json:"hash"`
	ParentHash   common.Hash          `json:"parentHash"`
	Timestamp    uint64               `json:"timestamp"`
	Part         int                  `json:"part"`
	Parts        int                  `json:"parts"`
	Transactions []compactTransaction `json:"transactions"`
}

type compactTransaction struct {
	Index   uint            `json:"txIndex"`
	Hash    common.Hash     `json:"txHash"`
	Changes []compactChange `json:"changes"`
}

type compactChange struct {
	Index   uint           `json:"logIndex"`
	Emitter common.Address `json:"emitter"`
	Name    string         `json:"name"`
	Args    map[string]any `json:"args"`
}

// The source ABIs are pinned to the same versions as DeploymentDecoder. Some
// registry events have a projection with different names or omitted fields, so
// the generic wire representation is built from the original log arguments.
type compactEvent struct {
	name           string
	indexed, plain abi.Arguments
}

type eventSet map[common.Hash]compactEvent

type compactContracts struct {
	core, registry, broadcaster eventSet
}

var compactABIs = sync.OnceValues(func() (compactContracts, error) {
	var sets compactContracts
	decoder, err := NewDeploymentDecoder(model.Deployment{})
	if err != nil {
		return sets, err
	}
	for _, source := range []struct {
		abi    abi.ABI
		events *eventSet
	}{
		{decoder.protocol.abi, &sets.core},
		{decoder.registry, &sets.registry},
		{decoder.broadcaster, &sets.broadcaster},
	} {
		contract := source.abi
		events := make(eventSet, len(contract.Events))
		for _, e := range contract.Events {
			if e.Anonymous || e.RawName != e.Name || events[e.ID].name != "" {
				return sets, fmt.Errorf("ambiguous compact event %q", e.Name)
			}
			def := compactEvent{name: e.Name, plain: e.Inputs.NonIndexed()}
			names := make(map[string]bool, len(e.Inputs))
			for _, field := range e.Inputs {
				if field.Name == "" || names[field.Name] {
					return sets, fmt.Errorf("ambiguous compact argument %s.%s", e.Name, field.Name)
				}
				names[field.Name] = true
				if !field.Indexed {
					continue
				}
				// Only static value types can be recovered from a topic.
				switch field.Type.T {
				case abi.AddressTy, abi.UintTy, abi.BoolTy, abi.FixedBytesTy:
				default:
					return sets, fmt.Errorf("unsupported indexed argument %s.%s", e.Name, field.Name)
				}
				field.Indexed = false // unpack these words separately from log.Data
				def.indexed = append(def.indexed, field)
			}
			events[e.ID] = def
		}
		*source.events = events
	}
	return sets, nil
})

func compactLog(d model.Deployment, l types.Log) (compactChange, error) {
	sets, err := compactABIs()
	if err != nil {
		return compactChange{}, err
	}
	var events eventSet
	switch {
	case l.Address == d.Protocol && l.BlockNumber >= d.FromBlock:
		events = sets.core
	case d.Registry != nil && l.Address == d.Registry.Address && l.BlockNumber >= d.Registry.FromBlock:
		events = sets.registry
	case d.BroadcasterRegistry != nil && l.Address == d.BroadcasterRegistry.Address && l.BlockNumber >= d.BroadcasterRegistry.FromBlock:
		events = sets.broadcaster
	default:
		return compactChange{}, errors.New("unknown or inactive compact event emitter")
	}
	if len(l.Topics) == 0 {
		return compactChange{}, errors.New("missing event signature")
	}
	e, ok := events[l.Topics[0]]
	if !ok {
		return compactChange{}, fmt.Errorf("unknown event signature %s", l.Topics[0])
	}
	if len(l.Topics) != 1+len(e.indexed) {
		return compactChange{}, fmt.Errorf("invalid topic count for %s", e.name)
	}
	args := make(map[string]any, len(e.indexed)+len(e.plain))
	words := make([]byte, 0, common.HashLength*len(e.indexed))
	for _, t := range l.Topics[1:] {
		words = append(words, t[:]...)
	}
	if err := compactArgs(args, e.indexed, words); err != nil {
		return compactChange{}, fmt.Errorf("%s topics: %w", e.name, err)
	}
	if err := compactArgs(args, e.plain, l.Data); err != nil {
		return compactChange{}, fmt.Errorf("%s data: %w", e.name, err)
	}
	return compactChange{Index: l.Index, Emitter: l.Address, Name: e.name, Args: args}, nil
}

func compactArgs(out map[string]any, fields abi.Arguments, data []byte) (err error) {
	// Keep malformed tuple input from aborting the indexing process.
	defer func() {
		if recover() != nil {
			err = errors.New("malformed compact event arguments")
		}
	}()
	vals, err := fields.Unpack(data)
	if err != nil {
		return err
	}
	// Reject trailing bytes, invalid padding and noncanonical dynamic offsets.
	packed, err := fields.Pack(vals...)
	if err != nil || !bytes.Equal(packed, data) {
		return errors.New("noncanonical ABI encoding")
	}
	for i, field := range fields {
		v, err := compactValue(field.Type, reflect.ValueOf(vals[i]))
		if err != nil {
			return fmt.Errorf("%s: %w", field.Name, err)
		}
		out[field.Name] = v
	}
	return nil
}

// ABI field names (including nested tuples) and integer widths must survive
// the round trip even when Go maps several widths to the same *big.Int type.
func compactValue(t abi.Type, v reflect.Value) (any, error) {
	switch t.T {
	case abi.UintTy:
		if t.Size == 8 || t.Size == 16 || t.Size == 32 || t.Size == 64 {
			return strconv.FormatUint(v.Uint(), 10), nil
		}
		n := v.Interface().(*big.Int)
		if n.Sign() < 0 || n.BitLen() > t.Size {
			return nil, fmt.Errorf("value exceeds uint%d", t.Size)
		}
		return n.String(), nil
	case abi.TupleTy:
		out := make(map[string]any, len(t.TupleElems))
		for i, elem := range t.TupleElems {
			value, err := compactValue(*elem, v.Field(i))
			if err != nil {
				return nil, err
			}
			out[t.TupleRawNames[i]] = value
		}
		return out, nil
	case abi.SliceTy, abi.ArrayTy:
		out := make([]any, v.Len())
		for i := range out {
			value, err := compactValue(*t.Elem, v.Index(i))
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	case abi.StringTy:
		if !utf8.ValidString(v.String()) {
			return nil, errors.New("invalid UTF-8 string")
		}
		return v.String(), nil
	case abi.BytesTy, abi.FixedBytesTy, abi.AddressTy, abi.BoolTy:
		return eventJSON(v.Interface()), nil
	default:
		return nil, fmt.Errorf("unsupported ABI type %s", t)
	}
}

// CompactParts derives public blocks from the deployment's logs while indexing.
// Empty heights have no rows. The original block and every returned part must
// be committed together.
func CompactParts(d model.Deployment, b model.Batch) ([]compact.Part, error) {
	if len(b.Logs) == 0 {
		return nil, nil
	}
	if b.Block.Number > compact.MaxSafeInteger || b.Block.Timestamp > compact.MaxSafeInteger || b.Block.Hash == (common.Hash{}) {
		return nil, errors.New("invalid compact block identity")
	}
	block := compactBlock{Height: b.Block.Number, Hash: b.Block.Hash, ParentHash: b.Block.ParentHash, Timestamp: b.Block.Timestamp, Parts: 1}
	logs := append([]types.Log(nil), b.Logs...)
	sort.Slice(logs, func(i, j int) bool { return logs[i].Index < logs[j].Index })
	seen := make(map[common.Hash]bool)
	var tx *compactTransaction
	for i, l := range logs {
		if l.Removed || l.BlockHash != block.Hash || l.BlockNumber != block.Height ||
			l.Address == (common.Address{}) || l.TxHash == (common.Hash{}) ||
			uint64(l.Index) > compact.MaxSafeInteger || uint64(l.TxIndex) > compact.MaxSafeInteger {
			return nil, fmt.Errorf("invalid compact log identity at index %d", l.Index)
		}
		if i > 0 && logs[i-1].Index == l.Index {
			return nil, fmt.Errorf("duplicate log index %d", l.Index)
		}
		if tx == nil || tx.Index != l.TxIndex {
			if seen[l.TxHash] || (tx != nil && tx.Index > l.TxIndex) {
				return nil, errors.New("inconsistent transaction order")
			}
			seen[l.TxHash] = true
			block.Transactions = append(block.Transactions, compactTransaction{Index: l.TxIndex, Hash: l.TxHash})
			tx = &block.Transactions[len(block.Transactions)-1]
		} else if tx.Hash != l.TxHash {
			return nil, errors.New("conflicting transaction hashes at the same index")
		}
		change, err := compactLog(d, l)
		if err != nil {
			return nil, fmt.Errorf("compact log %d: %w", l.Index, err)
		}
		tx.Changes = append(tx.Changes, change)
	}
	return encodeCompactBlock(block, len(logs), compact.HardBytes-compact.EnvelopeBytes, compact.MaxEvents)
}

// A block over the page target still travels intact if it fits the hard
// budgets. Only larger blocks incur the cost of planning transaction cuts.
func encodeCompactBlock(block compactBlock, count, maxBytes, maxEvents int) ([]compact.Part, error) {
	raw, err := json.Marshal(block)
	if err != nil {
		return nil, err
	}
	whole := compact.Part{Parts: 1, TxCount: len(block.Transactions), EventCount: count, Bytes: len(raw)}
	if count <= maxEvents && len(raw) <= maxBytes {
		whole.Data = raw
		return []compact.Part{whole}, nil
	}
	whole.Oversize = true
	txs := block.Transactions
	sizes := make([]int, len(txs))
	for i, tx := range txs {
		body, err := json.Marshal(tx)
		if err != nil {
			return nil, err
		}
		sizes[i] = len(body)
	}
	// Measure the empty envelope once. Replan only if the resulting part
	// count grows another decimal digit, changing the exact JSON overhead.
	block.Transactions = txs[:0]
	header, err := json.Marshal(block)
	if err != nil {
		return nil, err
	}
	base := len(header) - 2 // exclude the single digit in each of part and parts
	var ends []int
	for digits := 1; ; digits++ {
		ends = ends[:0]
		used, events := 0, 0
		for i, tx := range txs {
			n := len(tx.Changes)
			overhead := base + digits + len(strconv.Itoa(len(ends)))
			if used > 0 && (events+n > maxEvents || overhead+used+1+sizes[i] > maxBytes) {
				ends = append(ends, i)
				overhead = base + digits + len(strconv.Itoa(len(ends)))
				used, events = 0, 0
			}
			if n > maxEvents || overhead+sizes[i] > maxBytes {
				return []compact.Part{whole}, nil
			}
			if used > 0 {
				used++ // comma
			}
			used += sizes[i]
			events += n
		}
		ends = append(ends, len(txs))
		if len(strconv.Itoa(len(ends))) == digits {
			break
		}
	}
	parts := make([]compact.Part, len(ends))
	start := 0
	for i, end := range ends {
		block.Part, block.Parts = i, len(ends)
		block.Transactions = txs[start:end]
		body, err := json.Marshal(block)
		if err != nil {
			return nil, err
		}
		events := 0
		for _, tx := range block.Transactions {
			events += len(tx.Changes)
		}
		if len(body) > maxBytes || events > maxEvents {
			return nil, errors.New("incorrect compact fragment size")
		}
		parts[i] = compact.Part{Part: i, Parts: len(ends), TxCount: end - start, EventCount: events, Bytes: len(body), Data: body}
		start = end
	}
	return parts, nil
}
