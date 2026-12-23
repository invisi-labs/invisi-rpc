// Package compact defines storage and paging contracts for public protocol events.
package compact

import (
	"encoding/json"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

const (
	IndexVersion   = 5 // database format, independent of the wire format
	Version        = 1
	MaxRange       = 1_000_000 // inclusive heights per anchored request
	MaxSafeInteger = 1<<53 - 1
	TargetBytes    = 2 << 20
	HardBytes      = 8 << 20
	EnvelopeBytes  = 4096 // reserved for the page, cursor and separators outside blocks
	MaxEvents      = 9999
	MaxParts       = 2048
)

var (
	ErrNotReady = errors.New("compact history unavailable")
	ErrAnchor   = errors.New("compact history anchor or cursor changed")
	ErrOversize = errors.New("compact transaction exceeds the page limits")
	ErrConflict = errors.New("compact index or finality conflict")
)

// Part holds one pre-encoded block fragment or an explicit oversize marker.
type Part struct {
	Part, Parts, TxCount, EventCount, Bytes int
	Oversize                                bool
	Data                                    json.RawMessage
}

// Position is the first undelivered block or fragment in scan order.
// Within a block both scan directions use increasing part numbers.
type Position struct {
	Height uint64 `json:"height"`
	Part   int    `json:"part"`
}

// Anchor is the effective end of this scan, including all of its pages.
// It is carried in the cursor, never exposed as another progress field.
type Anchor struct {
	Height uint64
	Hash   common.Hash
}

type Query struct {
	FromBlock, ToBlock uint64
	BlockHash          common.Hash // zero only for the first page of an automatic range
	Direction          string
	Next               *Position
}

type Covered struct {
	From    uint64      `json:"from"`
	Through uint64      `json:"through"`
	EndHash common.Hash `json:"endHash"`
}

type Page struct {
	Anchor  Anchor
	Covered *Covered
	Blocks  []json.RawMessage
	Next    *Position
}
