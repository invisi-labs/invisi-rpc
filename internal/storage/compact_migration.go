package storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	"github.com/invisi-labs/invisi-rpc/internal/protocol"
)

// Run under the schema lock, before exposing this store. A missing table is
// significant for every v5 deployment, even if this particular deployment is new.
func (w compactWriter) prepareFormat(hadTable bool) (bool, error) {
	if !hadTable {
		var lost bool
		if err := w.row("SELECT EXISTS(SELECT 1 FROM invisi_index_formats WHERE version=$1)", compact.IndexVersion).Scan(&lost); err != nil {
			return false, err
		}
		if lost {
			return false, errors.New("missing compact table for a migrated deployment")
		}
	}
	var version int
	err := w.row("SELECT version FROM invisi_index_formats WHERE deployment=$1", w.key).Scan(&version)
	if missingCompactRow(err) {
		var populated bool
		if err = w.row("SELECT EXISTS(SELECT 1 FROM invisi_blocks WHERE deployment=$1)", w.key).Scan(&populated); err != nil {
			return false, err
		}
		if populated {
			return false, errors.New("missing index format for existing history")
		}
		return false, w.exec("INSERT INTO invisi_index_formats VALUES($1,$2)", w.key, compact.IndexVersion)
	}
	if err != nil {
		return false, err
	}
	switch version {
	case compact.IndexVersion:
		return false, nil
	case 4:
		return true, nil
	default:
		return false, errors.New("unsupported index format (legacy or incompatible): reset/recreate the development index in a separate database from the current Core deployment; shard/slot history cannot be converted to grant IDs")
	}
}

type compactWriteTx func(context.Context, func(compactWriter) error) error

func (s *Store) withCompactWriter(ctx context.Context, fn func(compactWriter) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.lock(ctx, tx); err != nil {
		return err
	}
	if err = fn(s.compactWriter(ctx, tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *SQLiteStore) withCompactWriter(ctx context.Context, fn func(compactWriter) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = fn(s.compactWriter(ctx, tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type compactBackfillBlock struct {
	block model.Block
	parts []compact.Part
}

// v4 migration delays startup of this store, but does not hold the schema lock
// or a writer transaction during decoding. Pages are restartable: v4 remains
// unpublished until every page and the original checkpoint have been checked.
func migrateCompact(ctx context.Context, d model.Deployment, read compactReader, write compactWriteTx) error {
	next := d.IndexFromBlock()
	var tip model.Block
	var empty bool
	err := write(ctx, func(w compactWriter) error {
		var lo, hi sql.NullInt64
		if err := w.row("SELECT min(number),max(number) FROM invisi_blocks WHERE deployment=$1", w.key).Scan(&lo, &hi); err != nil {
			return err
		}
		if !hi.Valid {
			empty = true
			return nil
		}
		if !lo.Valid || lo.Int64 < 0 || uint64(lo.Int64) != next || hi.Int64 < lo.Int64 {
			return compact.ErrConflict
		}
		tip.Number = uint64(hi.Int64)
		var err error
		tip.Hash, err = w.hash(tip.Number)
		return err
	})
	if err != nil {
		return err
	}
	var previous common.Hash
	for {
		var page []compactBackfillBlock
		if !empty {
			err = read(ctx, func(s compactSnapshot) error {
				var e error
				page, e = s.backfillPage(d, next, tip.Number, previous)
				return e
			})
			if err != nil {
				return err
			}
			if len(page) == 0 {
				return compact.ErrConflict
			}
			last := page[len(page)-1].block
			next, previous = last.Number+1, last.Hash
		}
		done := empty || next > tip.Number
		err = write(ctx, func(w compactWriter) error {
			var version int
			if err := w.row("SELECT version FROM invisi_index_formats WHERE deployment=$1", w.key).Scan(&version); err != nil {
				return err
			}
			if version == compact.IndexVersion {
				// Another opener verified and committed this deployment.
				done = true
				return nil
			}
			if version != 4 {
				return compact.ErrConflict
			}
			if !empty {
				if err := w.publishBackfillPage(page); err != nil {
					return err
				}
			}
			if !done {
				return nil
			}
			// Startup migration requires old writers to be stopped. Fail closed
			// if the index changed outside this process, even when originally empty.
			var height uint64
			var hash []byte
			err := w.row("SELECT number,hash FROM invisi_blocks WHERE deployment=$1 ORDER BY number DESC LIMIT 1", w.key).Scan(&height, &hash)
			if missingCompactRow(err) {
				if !empty {
					return compact.ErrConflict
				}
			} else if err != nil {
				return err
			} else if empty || height != tip.Number || previous != tip.Hash || !bytes.Equal(hash, tip.Hash[:]) {
				return compact.ErrConflict
			}
			return w.exec("UPDATE invisi_index_formats SET version=$2 WHERE deployment=$1 AND version=4", w.key, compact.IndexVersion)
		})
		if err != nil || done {
			return err
		}
	}
}

// Bound both the number and size of buffered blocks. A single large block
// stays intact. Empty blocks must also have a complete, contiguous source.
func (s compactSnapshot) backfillPage(d model.Deployment, next, tip uint64, previous common.Hash) ([]compactBackfillBlock, error) {
	// Legacy empty slices may be encoded as [] or null. A missing field is
	// ambiguous and must not be treated as an empty block.
	present := `(batch -> 'logs') IS NOT NULL`
	if s.sqlite {
		present = `json_type(batch,'$.logs') IS NOT NULL`
	}
	rows, err := s.rows(`SELECT number,hash,parent_hash,batch,`+present+` FROM invisi_blocks
 WHERE deployment=$1 AND number BETWEEN $2 AND $3 ORDER BY number LIMIT 128`, s.key, next, tip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []compactBackfillBlock
	size := 0
	for rows.Next() {
		var number uint64
		var hash, parent, raw []byte
		var hasLogs bool
		if err := rows.Scan(&number, &hash, &parent, &raw, &hasLogs); err != nil {
			return nil, err
		}
		if !hasLogs {
			return nil, fmt.Errorf("block %d: %w", number, errMissingLogs)
		}
		var b model.Batch
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, fmt.Errorf("decode indexed block %d: %w", number, err)
		}
		if number != next || b.Block.Number != number || b.Block.Hash == (common.Hash{}) ||
			!bytes.Equal(hash, b.Block.Hash[:]) || !bytes.Equal(parent, b.Block.ParentHash[:]) ||
			(number > d.IndexFromBlock() && b.Block.ParentHash != previous) {
			return nil, fmt.Errorf("discontinuous compact source at %d: %w", number, compact.ErrConflict)
		}
		if missingSourceLogs(b) {
			return nil, fmt.Errorf("block %d: %w", number, errMissingLogs)
		}
		parts, err := protocol.CompactParts(d, b)
		if err != nil {
			return nil, fmt.Errorf("encode compact block %d: %w", number, err)
		}
		page = append(page, compactBackfillBlock{b.Block, parts})
		next, previous = number+1, b.Block.Hash
		size += len(raw)
		if size >= compact.HardBytes {
			break
		}
	}
	return page, rows.Err()
}

// Recheck the original branch under the deployment lock. Existing identical
// pages survive a restart. Missing or stale parts are replaced atomically.
func (w compactWriter) publishBackfillPage(page []compactBackfillBlock) error {
	lo, hi := page[0].block.Number, page[len(page)-1].block.Number
	rows, err := w.rows("SELECT number,hash,parent_hash FROM invisi_blocks WHERE deployment=$1 AND number BETWEEN $2 AND $3 ORDER BY number", w.key, lo, hi)
	if err != nil {
		return err
	}
	defer rows.Close()
	for _, v := range page {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return compact.ErrConflict
		}
		var number uint64
		var hash, parent []byte
		if err := rows.Scan(&number, &hash, &parent); err != nil {
			return err
		}
		if number != v.block.Number || !bytes.Equal(hash, v.block.Hash[:]) || !bytes.Equal(parent, v.block.ParentHash[:]) {
			return compact.ErrConflict
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// Use the same partial-index predicate that will authorize empty spans
	// after migration, with one entry per complete nonempty block.
	plan := compactPlan{lo: lo, hi: hi}
	for _, v := range page {
		if len(v.parts) != 0 {
			plan.items = append(plan.items, compactMeta{height: v.block.Number, parts: 1})
		}
	}
	if err := w.checkNonempty(plan); err != nil {
		return err
	}
	if ok, err := w.matchesPage(page); err != nil || ok {
		return err
	}
	if err := w.exec("DELETE FROM invisi_compact_blocks WHERE deployment=$1 AND format_version=$2 AND block_number BETWEEN $3 AND $4", w.key, compact.Version, lo, hi); err != nil {
		return err
	}
	for _, v := range page {
		if err := w.insertParts(v.block.Number, v.parts); err != nil {
			return err
		}
	}
	ok, err := w.matchesPage(page)
	if err != nil {
		return err
	}
	if !ok {
		return compact.ErrConflict
	}
	return nil
}

func (w compactWriter) matchesPage(page []compactBackfillBlock) (bool, error) {
	rows, err := w.rows(`SELECT block_number,part,parts,tx_count,event_count,compact_bytes,oversize,compact_data
 FROM invisi_compact_blocks WHERE deployment=$1 AND format_version=$2 AND block_number BETWEEN $3 AND $4
 ORDER BY block_number,part`, w.key, compact.Version, page[0].block.Number, page[len(page)-1].block.Number)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for _, v := range page {
		for _, p := range v.parts {
			if !rows.Next() {
				return false, rows.Err()
			}
			var h uint64
			var got compact.Part
			var marker int
			var raw []byte
			if err := rows.Scan(&h, &got.Part, &got.Parts, &got.TxCount, &got.EventCount, &got.Bytes, &marker, &raw); err != nil {
				return false, err
			}
			if h != v.block.Number || got.Part != p.Part || got.Parts != p.Parts ||
				got.TxCount != p.TxCount || got.EventCount != p.EventCount || got.Bytes != p.Bytes ||
				(marker == 1) != p.Oversize || !bytes.Equal(p.Data, raw) {
				return false, nil
			}
		}
	}
	return !rows.Next(), rows.Err()
}
