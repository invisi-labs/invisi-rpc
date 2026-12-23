package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	"github.com/invisi-labs/invisi-rpc/internal/protocol"
	"github.com/jackc/pgx/v5"
)

// All compact writes use the transaction already protecting the raw batch.
type compactWriter struct {
	compactSnapshot
	exec func(string, ...any) error
}

func (s *Store) compactWriter(ctx context.Context, tx pgx.Tx) compactWriter {
	return compactWriter{
		compactSnapshot: s.compactSnapshot(ctx, tx),
		exec:            func(q string, a ...any) error { _, err := tx.Exec(ctx, q, a...); return err },
	}
}

func (s *SQLiteStore) compactWriter(ctx context.Context, tx *sqliteTx) compactWriter {
	return compactWriter{
		compactSnapshot: s.compactSnapshot(ctx, tx),
		exec: func(q string, a ...any) error {
			_, err := tx.Exec(ctx, strings.ReplaceAll(q, "$", "?"), a...)
			return err
		},
	}
}

func missingSourceLogs(b model.Batch) bool {
	return len(b.Logs) == 0 && (len(b.Events) > 0 || len(b.CreatedTrees) > 0 ||
		len(b.Insertions) > 0 || len(b.Outputs) > 0 || len(b.CreditStates) > 0 ||
		len(b.CreditNullifiers) > 0 || len(b.Nullifiers) > 0 || len(b.Registrations) > 0 || len(b.Broadcasters) > 0)
}

var errMissingLogs = errors.New("indexed projections require original protocol logs")

func (w compactWriter) applyCompact(d model.Deployment, b model.Batch) error {
	parts, err := protocol.CompactParts(d, b)
	if err != nil {
		return fmt.Errorf("encode compact block %d: %w", b.Block.Number, err)
	}
	return w.insertParts(b.Block.Number, parts)
}

func (w compactWriter) insertParts(height uint64, parts []compact.Part) error {
	for _, p := range parts {
		marker := 0
		var data any = []byte(p.Data)
		if p.Oversize {
			marker = 1
			data = nil
		}
		if err := w.exec(`INSERT INTO invisi_compact_blocks
 (deployment,format_version,block_number,part,parts,tx_count,event_count,compact_bytes,oversize,compact_data)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
			w.key, compact.Version, height, p.Part, p.Parts, p.TxCount, p.EventCount, p.Bytes, marker, data); err != nil {
			return fmt.Errorf("insert compact block %d part %d: %w", height, p.Part, err)
		}
	}
	return nil
}
