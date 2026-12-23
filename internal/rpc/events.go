package rpc

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/finality"
	"github.com/invisi-labs/invisi-rpc/internal/model"
)

type compactStore interface {
	CompactPage(context.Context, compact.Query) (compact.Page, error)
}

type EventsRequest struct {
	FromBlock uint64      `json:"fromBlock"`
	ToBlock   uint64      `json:"toBlock"`
	BlockHash common.Hash `json:"blockHash,omitzero"`
	Direction string      `json:"direction"`
	Cursor    string      `json:"cursor,omitempty"`
}

type EventsPage struct {
	CompactVersion  int               `json:"compactVersion"`
	ChainID         string            `json:"chainId"`
	ProtocolAddress common.Address    `json:"protocolAddress"`
	Direction       string            `json:"direction"`
	Covered         *compact.Covered  `json:"covered"`
	Blocks          []json.RawMessage `json:"blocks"`
	NextCursor      *string           `json:"nextCursor"`
}

var errEventParams = errors.New("invalid compact event request")

// Heights may legitimately be zero. Reject duplicate and case-folded keys.
// Only omission selects automatic bounds. A supplied hash must be nonzero.
func (r *EventsRequest) UnmarshalJSON(raw []byte) error {
	var v EventsRequest
	fields := map[string]any{
		"fromBlock": &v.FromBlock, "toBlock": &v.ToBlock, "blockHash": &v.BlockHash,
		"direction": &v.Direction, "cursor": &v.Cursor,
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return errEventParams
	}
	for d.More() {
		t, err := d.Token()
		key, ok := t.(string)
		dst := fields[key]
		if err != nil || !ok || dst == nil {
			return errEventParams
		}
		// A JSON null clears the interface. Other values decode into the
		// typed pointer, so zero never doubles as a missing-field marker.
		if d.Decode(&dst) != nil || dst == nil {
			return errEventParams
		}
		delete(fields, key)
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return errEventParams
	}
	if (fields["cursor"] == nil && v.Cursor == "") ||
		(fields["blockHash"] == nil && v.BlockHash == (common.Hash{})) {
		return errEventParams
	}
	delete(fields, "cursor")
	delete(fields, "blockHash")
	if len(fields) > 0 {
		return errEventParams
	}
	*r = v
	return nil
}

// Public errors here are a closed set. A backend-provided ErrorCode must never
// make a transient failure look like a single, permanently oversized transaction.
func eventsPublicError(err error) error {
	switch {
	case errors.Is(err, errEventParams):
		return publicError{-32602}
	case errors.Is(err, compact.ErrNotReady), errors.Is(err, finality.ErrIndexUnavailable):
		return publicError{-32101}
	case errors.Is(err, compact.ErrAnchor):
		return publicError{-32102}
	case errors.Is(err, compact.ErrOversize):
		return publicError{-32103}
	case errors.Is(err, compact.ErrConflict), errors.Is(err, model.ErrFinalityConflict):
		return publicError{-32104}
	default:
		return publicError{-32000}
	}
}

// GetEvents returns a sparse page for one fixed, finalized interval. The
// storage transaction also validates the requested end hash and covered end.
func (a *API) GetEvents(ctx context.Context, r EventsRequest) (*EventsPage, error) {
	if r.FromBlock < a.Deployment.IndexFromBlock() || r.ToBlock < r.FromBlock ||
		r.ToBlock > compact.MaxSafeInteger || r.ToBlock-r.FromBlock >= compact.MaxRange ||
		(r.Direction != "forward" && r.Direction != "backward") {
		return nil, errEventParams
	}
	q := compact.Query{FromBlock: r.FromBlock, ToBlock: r.ToBlock, BlockHash: r.BlockHash, Direction: r.Direction}
	if r.Cursor != "" {
		if err := a.resumeEventQuery(r, &q); err != nil {
			return nil, err
		}
	}
	store, ok := a.Store.(compactStore)
	if !ok {
		return nil, compact.ErrNotReady
	}
	if err := a.checkIndex(); err != nil {
		return nil, err
	}
	page, err := store.CompactPage(ctx, q)
	if err != nil {
		return nil, err
	}
	// Never sign an unbounded, regressive or nonadvancing continuation.
	if !continuousPage(q, page) {
		return nil, compact.ErrConflict
	}
	result := &EventsPage{
		CompactVersion: compact.Version, ChainID: a.Deployment.ChainID, ProtocolAddress: a.Deployment.Protocol,
		Direction: r.Direction, Covered: page.Covered, Blocks: page.Blocks,
	}
	if result.Blocks == nil {
		result.Blocks = []json.RawMessage{}
	}
	if page.Next != nil {
		token, err := a.eventCursor(r, page.Anchor, *page.Next)
		if err != nil {
			return nil, err
		}
		result.NextCursor = &token
	}
	// This checks the actual JSON-RPC result including separators, cursor and
	// JSON escaping. The store reserves space for these before fetching blobs.
	encoded, err := json.Marshal(result)
	if err != nil || len(encoded) > compact.HardBytes {
		return nil, compact.ErrConflict
	}
	if err := a.checkIndex(); err != nil {
		return nil, err
	}
	return result, nil
}

// Only complete heights count as coverage. An incomplete first height
// must ship at least one fragment and resume within that same height.
func continuousPage(q compact.Query, page compact.Page) bool {
	end := page.Anchor
	if end.Hash == (common.Hash{}) || end.Height > q.ToBlock {
		return false
	}
	if q.BlockHash != (common.Hash{}) && (end.Height != q.ToBlock || end.Hash != q.BlockHash) {
		return false // Explicit anchors and continuations cannot be shortened.
	}
	from, to := q.FromBlock, end.Height
	if to < from {
		// A healthy index without any overlap is a wait, never empty coverage.
		return q.Next == nil && page.Covered == nil && page.Next == nil && len(page.Blocks) == 0
	}
	forward := q.Direction == "forward"
	start := compact.Position{Height: from}
	if !forward {
		start.Height = to
	}
	if q.Next != nil {
		start = *q.Next
	}
	next, covered := page.Next, page.Covered
	if (next != nil && next.Part < 0) || (len(page.Blocks) == 0 && (start.Part > 0 || (next != nil && next.Part > 0))) {
		return false
	}
	if covered == nil {
		return next != nil && next.Height == start.Height && next.Part > start.Part
	}
	if covered.From > covered.Through || covered.From < from || covered.Through > to ||
		covered.EndHash == (common.Hash{}) || (covered.Through == to && covered.EndHash != end.Hash) {
		return false
	}
	if forward {
		return covered.From == start.Height && ((next == nil && covered.Through == to) ||
			(next != nil && covered.Through < to && next.Height == covered.Through+1))
	}
	return covered.Through == start.Height && ((next == nil && covered.From == from) ||
		(next != nil && covered.From > from && next.Height == covered.From-1))
}

var processCursorKey = func() (key [32]byte) {
	rand.Read(key[:])
	return key
}()

// The cursor pins both the original request (including whether the caller
// supplied a hash) and the effective endpoint selected by the first snapshot.
// Only the endpoint, next position and MAC travel on the wire.
const cursorDataSize = 3*8 + common.HashLength

func (a *API) eventCursor(r EventsRequest, end compact.Anchor, p compact.Position) (string, error) {
	key := a.CompactCursorKey
	if key == ([32]byte{}) {
		key = processCursorKey
	}
	r.Cursor = ""
	mac := hmac.New(sha256.New, key[:])
	scope := struct {
		Domain        string
		Index, Format int
		Deployment    model.Deployment
		Request       EventsRequest
	}{"invisi_getEvents/cursor/v2", compact.IndexVersion, compact.Version, a.Deployment, r}
	if err := json.NewEncoder(mac).Encode(scope); err != nil {
		return "", err
	}
	var raw [cursorDataSize + sha256.Size]byte
	binary.BigEndian.PutUint64(raw[:8], p.Height)
	binary.BigEndian.PutUint64(raw[8:16], uint64(p.Part))
	binary.BigEndian.PutUint64(raw[16:24], end.Height)
	copy(raw[24:cursorDataSize], end.Hash[:])
	mac.Write(raw[:cursorDataSize])
	return base64.RawURLEncoding.EncodeToString(mac.Sum(raw[:cursorDataSize])), nil
}

func (a *API) resumeEventQuery(r EventsRequest, q *compact.Query) error {
	const size = cursorDataSize + sha256.Size
	if len(r.Cursor) != base64.RawURLEncoding.EncodedLen(size) {
		return compact.ErrAnchor
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(r.Cursor)
	if err != nil || len(raw) != size {
		return compact.ErrAnchor
	}
	part := binary.BigEndian.Uint64(raw[8:16])
	if part > math.MaxInt {
		return compact.ErrAnchor
	}
	next := compact.Position{Height: binary.BigEndian.Uint64(raw[:8]), Part: int(part)}
	end := compact.Anchor{Height: binary.BigEndian.Uint64(raw[16:24]), Hash: common.Hash(raw[24:cursorDataSize])}
	want, err := a.eventCursor(r, end, next)
	if err != nil || !hmac.Equal([]byte(want), []byte(r.Cursor)) ||
		next.Height < r.FromBlock || next.Height > end.Height || end.Height > r.ToBlock || end.Hash == (common.Hash{}) ||
		(r.BlockHash != (common.Hash{}) && (end.Height != r.ToBlock || end.Hash != r.BlockHash)) {
		return compact.ErrAnchor
	}
	q.ToBlock, q.BlockHash, q.Next = end.Height, end.Hash, &next
	return nil
}
