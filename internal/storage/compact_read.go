package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/jackc/pgx/v5"
)

// Both planners operate on the same read snapshot. No network requests or
// writes are made while the snapshot is open.
type compactSnapshot struct {
	key    string
	sqlite bool
	row    func(string, ...any) pgx.Row
	rows   func(string, ...any) (rootRows, error)
}

type compactReader func(context.Context, func(compactSnapshot) error) error

func (s *Store) compactSnapshot(ctx context.Context, tx pgx.Tx) compactSnapshot {
	return compactSnapshot{key: s.key,
		row:  func(q string, a ...any) pgx.Row { return tx.QueryRow(ctx, q, a...) },
		rows: func(q string, a ...any) (rootRows, error) { return tx.Query(ctx, q, a...) },
	}
}

func (s *Store) readCompact(ctx context.Context, read func(compactSnapshot) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = read(s.compactSnapshot(ctx, tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *SQLiteStore) compactSnapshot(ctx context.Context, tx *sqliteTx) compactSnapshot {
	return compactSnapshot{key: s.key, sqlite: true,
		row: func(q string, a ...any) pgx.Row { return tx.QueryRow(ctx, compactBindings.Replace(q), a...) },
		rows: func(q string, a ...any) (rootRows, error) {
			// The literal SQLite JSON path contains a dollar sign.
			q = compactBindings.Replace(q)
			r, e := tx.Query(ctx, q, a...)
			if e != nil {
				return nil, e
			}
			return sqliteRootRows{r}, nil
		},
	}
}

func (s *SQLiteStore) readCompact(ctx context.Context, read func(compactSnapshot) error) error {
	tx, err := s.readPool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = read(s.compactSnapshot(ctx, tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

var compactBindings = strings.NewReplacer("$1", "?1", "$2", "?2", "$3", "?3", "$4", "?4", "$5", "?5", "$6", "?6", "$7", "?7")

func missingCompactRow(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || errors.Is(err, pgx.ErrNoRows)
}

func (s compactSnapshot) hash(h uint64) (common.Hash, error) {
	var buf []byte
	err := s.row("SELECT hash FROM invisi_blocks WHERE deployment=$1 AND number=$2", s.key, h).Scan(&buf)
	if missingCompactRow(err) || (err == nil && len(buf) != common.HashLength) {
		return common.Hash{}, compact.ErrConflict
	}
	if err != nil {
		return common.Hash{}, err
	}
	return common.BytesToHash(buf), nil
}

func (s *Store) CompactPage(ctx context.Context, q compact.Query) (compact.Page, error) {
	return readCompactPage(ctx, s.readCompact, s.deployment.IndexFromBlock(), q)
}
func (s *SQLiteStore) CompactPage(ctx context.Context, q compact.Query) (compact.Page, error) {
	return readCompactPage(ctx, s.readCompact, s.deployment.IndexFromBlock(), q)
}

// The persisted finalized anchor guards the branch. The indexed tip bounds
// coverage, including its reversible tail. Recheck both in a fresh snapshot.
func (s compactSnapshot) resolveAnchor(q compact.Query) (compact.Anchor, error) {
	var version, conflict int
	var raw []byte
	var tip sql.NullInt64
	err := s.row(`SELECT f.version, COALESCE(a.conflicted,0), COALESCE(a.block,'null'),
 (SELECT number FROM invisi_blocks WHERE deployment=$1 ORDER BY number DESC LIMIT 1)
 FROM invisi_index_formats f LEFT JOIN invisi_finalized_anchors a ON a.deployment=f.deployment
 WHERE f.deployment=$1`, s.key).Scan(&version, &conflict, &raw, &tip)
	if missingCompactRow(err) {
		return compact.Anchor{}, compact.ErrConflict
	}
	if err != nil {
		return compact.Anchor{}, err
	}
	if conflict != 0 {
		return compact.Anchor{}, compact.ErrConflict
	}
	if version != compact.IndexVersion {
		return compact.Anchor{}, compact.ErrNotReady
	}
	anchor, err := decodeAnchor(raw, nil)
	if err != nil {
		return compact.Anchor{}, compact.ErrConflict
	}
	if anchor == nil {
		return compact.Anchor{}, compact.ErrNotReady
	}
	if !tip.Valid || tip.Int64 < 0 || anchor.Number > uint64(tip.Int64) || anchor.Number > compact.MaxSafeInteger || anchor.Hash == (common.Hash{}) {
		return compact.Anchor{}, compact.ErrConflict
	}
	h, err := s.hash(anchor.Number)
	if err != nil {
		return compact.Anchor{}, err
	}
	if h != anchor.Hash {
		return compact.Anchor{}, compact.ErrConflict
	}
	// Only an unpinned first page may shorten the requested interval. An
	// explicit hash or a cursor always requires the exact indexed endpoint.
	indexedHead := uint64(tip.Int64)
	end := q.ToBlock
	if end > indexedHead {
		if q.BlockHash != (common.Hash{}) {
			return compact.Anchor{}, compact.ErrNotReady
		}
		end = indexedHead
	}
	if end != anchor.Number {
		h, err = s.hash(end)
		if err != nil {
			return compact.Anchor{}, err
		}
		if h == (common.Hash{}) {
			return compact.Anchor{}, compact.ErrConflict
		}
	}
	if q.BlockHash != (common.Hash{}) && h != q.BlockHash {
		return compact.Anchor{}, compact.ErrAnchor
	}
	return compact.Anchor{Height: end, Hash: h}, nil
}

func readCompactPage(ctx context.Context, read compactReader, first uint64, q compact.Query) (compact.Page, error) {
	if q.FromBlock < first || q.FromBlock > q.ToBlock || q.ToBlock > compact.MaxSafeInteger || q.ToBlock-q.FromBlock >= compact.MaxRange ||
		(q.Direction != "forward" && q.Direction != "backward") {
		return compact.Page{}, compact.ErrAnchor
	}
	if q.Next != nil && (q.BlockHash == (common.Hash{}) || q.Next.Height < q.FromBlock || q.Next.Height > q.ToBlock || q.Next.Part < 0) {
		return compact.Page{}, compact.ErrAnchor
	}
	var out compact.Page
	err := read(ctx, func(s compactSnapshot) error {
		end, err := s.resolveAnchor(q)
		if err != nil {
			return err
		}
		if end.Height < first {
			return compact.ErrConflict
		}
		out.Anchor = end
		// Pin the first snapshot for planning, the fresh read and all cursors.
		q.ToBlock, q.BlockHash = end.Height, end.Hash
		out.Blocks = []json.RawMessage{}
		if q.ToBlock < q.FromBlock {
			return nil // No verified overlap. Leave coverage and continuation unset.
		}
		plan, err := s.plan(q)
		if err != nil {
			return err
		}
		out.Next = plan.next
		if plan.lo <= plan.hi {
			if err := s.checkNonempty(plan); err != nil {
				return err
			}
			h := q.BlockHash // The effective endpoint was already verified.
			if plan.hi != q.ToBlock {
				h, err = s.hash(plan.hi)
				if err != nil {
					return err
				}
			}
			out.Covered = &compact.Covered{From: plan.lo, Through: plan.hi, EndHash: h}
		}
		if len(plan.items) > 0 {
			out.Blocks, err = s.bodies(plan)
		}
		return err
	})
	if err != nil {
		return compact.Page{}, err
	}
	// Catch a rollback or a newly raised fence after releasing the first
	// snapshot. A newer tip with unchanged endpoints is safe.
	err = read(ctx, func(s compactSnapshot) error {
		if _, err := s.resolveAnchor(q); err != nil {
			return err
		}
		if c := out.Covered; c != nil && c.Through != q.ToBlock {
			h, err := s.hash(c.Through)
			if err != nil {
				return err
			}
			if h != c.EndHash {
				return compact.ErrAnchor
			}
		}
		return nil
	})
	if err != nil {
		return compact.Page{}, err
	}
	return out, nil
}
