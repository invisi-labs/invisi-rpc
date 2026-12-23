package storage

import (
	"encoding/json"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
)

type compactMeta struct {
	height                              uint64
	part, parts, size, events, oversize int
}

type compactPlan struct {
	lo, hi        uint64 // lo > hi means only a fragment advanced
	backward      bool
	items         []compactMeta // in transmission order
	next          *compact.Position
	bytes, events int
}

// Restrict the range seek to part zero. This lets both directions use
// the same ordered index. A split block is read separately in part order.
func (s compactSnapshot) plan(q compact.Query) (compactPlan, error) {
	p := compactPlan{lo: q.FromBlock, hi: q.ToBlock, backward: q.Direction == "backward", bytes: compact.EnvelopeBytes}
	part := 0
	if q.Next != nil {
		if p.backward {
			p.hi = q.Next.Height
		} else {
			p.lo = q.Next.Height
		}
		part = q.Next.Part
	}
	order := "ASC"
	if p.backward {
		order = "DESC"
	}
	rows, err := s.rows(`SELECT block_number,part,parts,compact_bytes,event_count,oversize
 FROM invisi_compact_blocks WHERE deployment=$1 AND format_version=$2
 AND block_number BETWEEN $3 AND $4 AND part=0
 ORDER BY block_number `+order+` LIMIT $5`, s.key, compact.Version, p.lo, p.hi, compact.MaxParts+1)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	var split *compactMeta
	for rows.Next() {
		m, err := scanCompactMeta(rows)
		if err != nil {
			return p, err
		}
		if split != nil {
			p.stopBefore(m.height, 0)
			break
		}
		atStart := p.atStart(m.height)
		if part > 0 && (!atStart || part >= m.parts) {
			return p, compact.ErrAnchor
		}
		if m.oversize != 0 {
			if atStart {
				return p, compact.ErrOversize
			}
			p.stopBefore(m.height, 0)
			break
		}
		if m.parts > 1 {
			// A large height never straddles a page of ordinary blocks.
			if len(p.items) > 0 {
				p.stopBefore(m.height, 0)
				break
			}
			split = &m
			continue // one lookahead for the empty tail after its last part
		}
		if !p.add(m) {
			p.stopBefore(m.height, 0)
			break
		}
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	rows.Close()
	if split != nil {
		err = s.planFragments(&p, *split, part)
		return p, err
	}
	if part != 0 {
		return p, compact.ErrAnchor
	}
	return p, nil
}

func (p *compactPlan) atStart(h uint64) bool {
	if p.backward {
		return h == p.hi
	}
	return h == p.lo
}

// The next uncommitted height is never covered, even if we return some
// of its parts. Handle genesis without subtracting from zero.
func (p *compactPlan) stopBefore(height uint64, part int) {
	p.next = &compact.Position{Height: height, Part: part}
	if p.atStart(height) {
		p.lo, p.hi = 1, 0
		return
	}
	if p.backward {
		p.lo = height + 1
	} else {
		p.hi = height - 1
	}
}

func scanCompactMeta(rows rootRows) (compactMeta, error) {
	var m compactMeta
	if err := rows.Scan(&m.height, &m.part, &m.parts, &m.size, &m.events, &m.oversize); err != nil {
		return m, err
	}
	exceedsLimit := m.size > compact.HardBytes-compact.EnvelopeBytes || m.events > compact.MaxEvents
	if m.parts <= m.part || m.part < 0 || m.size <= 0 || m.events <= 0 || (m.oversize != 0) != exceedsLimit {
		return m, compact.ErrConflict
	}
	return m, nil
}

func (p *compactPlan) add(m compactMeta) bool {
	size := p.bytes + m.size
	if len(p.items) > 0 {
		size++ // comma between fragments
	}
	if len(p.items) >= compact.MaxParts || p.events+m.events > compact.MaxEvents ||
		(len(p.items) > 0 && size > compact.TargetBytes) {
		return false
	}
	p.items = append(p.items, m)
	p.bytes = size
	p.events += m.events
	return true
}

func (s compactSnapshot) planFragments(p *compactPlan, first compactMeta, start int) error {
	rows, err := s.rows(`SELECT block_number,part,parts,compact_bytes,event_count,oversize
 FROM invisi_compact_blocks WHERE deployment=$1 AND format_version=$2
 AND block_number=$3 AND part >= $4 ORDER BY part LIMIT $5`,
		s.key, compact.Version, first.height, start, compact.MaxParts+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanCompactMeta(rows)
		if err != nil {
			return err
		}
		if m.parts != first.parts || m.part != start+len(p.items) || m.oversize != 0 {
			return compact.ErrConflict
		}
		if !p.add(m) {
			p.stopBefore(m.height, m.part)
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if start+len(p.items) != first.parts {
		return compact.ErrConflict
	}
	return nil
}

// Match the partial index predicate exactly. PostgreSQL's JSON null is
// distinct from SQL NULL, so looking up element zero alone is insufficient.
func (s compactSnapshot) checkNonempty(p compactPlan) error {
	predicate := `jsonb_typeof(batch -> 'logs') = 'array' AND (batch -> 'logs' -> 0) IS NOT NULL`
	if s.sqlite {
		predicate = `json_type(batch,'$.logs[0]') IS NOT NULL`
	}
	rows, err := s.rows(`SELECT number FROM invisi_blocks WHERE deployment=$1
 AND number BETWEEN $2 AND $3 AND `+predicate+` ORDER BY number LIMIT $4`,
		s.key, p.lo, p.hi, compact.MaxParts+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	// Only compare newly completed heights. All fragments in a split page
	// belong to the same block.
	completed := p.items
	if len(completed) > 0 && completed[0].parts > 1 {
		if last := completed[len(completed)-1]; last.part+1 != last.parts {
			completed = nil
		} else {
			completed = completed[:1]
		}
	}
	for rows.Next() {
		var h uint64
		if err := rows.Scan(&h); err != nil {
			return err
		}
		if len(completed) == 0 {
			return compact.ErrConflict
		}
		if p.backward {
			if completed[len(completed)-1].height != h {
				return compact.ErrConflict
			}
			completed = completed[:len(completed)-1]
		} else {
			if completed[0].height != h {
				return compact.ErrConflict
			}
			completed = completed[1:]
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(completed) != 0 {
		return compact.ErrConflict
	}
	return nil
}

// Read only the planned slice, in one query. The subquery is an indexed
// lookup per changed block and never walks the empty heights in between.
func (s compactSnapshot) bodies(p compactPlan) ([]json.RawMessage, error) {
	first, last := p.items[0], p.items[len(p.items)-1]
	lo, hi := first.height, last.height
	order := "block_number,part"
	if p.backward && first.parts == 1 {
		lo, hi = hi, lo
		order = "block_number DESC,part DESC"
	}
	parts := ""
	args := []any{s.key, compact.Version, lo, hi, len(p.items) + 1}
	if first.parts > 1 {
		parts = " AND part BETWEEN $6 AND $7"
		args = append(args, first.part, last.part)
	}
	rows, err := s.rows(`SELECT block_number,part,tx_count,compact_data,
 (SELECT hash FROM invisi_blocks b WHERE b.deployment=c.deployment AND b.number=c.block_number)
 FROM invisi_compact_blocks c WHERE deployment=$1 AND format_version=$2
 AND block_number BETWEEN $3 AND $4`+parts+" ORDER BY "+order+" LIMIT $5", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]json.RawMessage, 0, len(p.items))
	for rows.Next() {
		var h uint64
		var part, txs int
		var data, hash []byte
		if err := rows.Scan(&h, &part, &txs, &data, &hash); err != nil {
			return nil, err
		}
		if len(out) >= len(p.items) {
			return nil, compact.ErrConflict
		}
		m := p.items[len(out)]
		if m.height != h || m.part != part || len(hash) != common.HashLength || !validCompactBody(data, common.BytesToHash(hash), m, txs) {
			return nil, fmt.Errorf("%w: invalid compact block %d part %d", compact.ErrConflict, h, part)
		}
		out = append(out, data)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) != len(p.items) {
		return nil, compact.ErrConflict
	}
	return out, nil
}

func validCompactBody(data []byte, hash common.Hash, m compactMeta, txs int) bool {
	if len(data) != m.size {
		return false
	}
	var block struct {
		Height       uint64
		Hash         common.Hash
		Part, Parts  int
		Transactions []struct{ Changes []struct{} }
	}
	if json.Unmarshal(data, &block) != nil || block.Height != m.height || block.Hash != hash ||
		block.Part != m.part || block.Parts != m.parts || len(block.Transactions) != txs {
		return false
	}
	n := 0
	for _, tx := range block.Transactions {
		if len(tx.Changes) == 0 {
			return false
		}
		n += len(tx.Changes)
	}
	return n == m.events
}
