package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	"github.com/invisi-labs/invisi-rpc/internal/testutil"
)

var testProtocolAddress = common.HexToAddress("0x123")

// Empty raw-only fixtures exercise a valid event with no typed projections.
func withSourceLog(b model.Batch, addr common.Address) model.Batch {
	b.Logs = []types.Log{{Address: addr, BlockNumber: b.Block.Number, BlockHash: b.Block.Hash, TxHash: b.Block.Hash,
		Topics: []common.Hash{crypto.Keccak256Hash([]byte("EIP712DomainChanged()"))}, Data: []byte{}}}
	return b
}

type compactWriteBackend interface {
	rangeBackend
	withCompactWriter(context.Context, func(compactWriter) error) error
}

func compactWriteFixture(t *testing.T, backend string) (model.Deployment, func() (compactWriteBackend, error)) {
	t.Helper()
	d := model.Deployment{ChainID: fmt.Sprintf("compact-write-%d", time.Now().UnixNano()), FromBlock: 10, Protocol: common.HexToAddress("0x123")}
	path := filepath.Join(t.TempDir(), "compact.db")
	return d, func() (compactWriteBackend, error) {
		if backend == "postgres" {
			url := os.Getenv("TEST_DATABASE_URL")
			if url == "" {
				t.Skip("TEST_DATABASE_URL is not set")
			}
			return OpenPostgres(context.Background(), url, d)
		}
		return OpenSQLite(context.Background(), path, d)
	}
}
func TestCompactWriteAndUpgrade(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			d, open := compactWriteFixture(t, backend)
			s, err := open()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if s != nil {
					s.Close()
				}
			}()
			blocks := headerBatches()
			blocks[1] = withSourceLog(blocks[1], d.Protocol)
			blocks[2].Logs = []types.Log{}
			bad := blocks[1]
			bad.Logs = append([]types.Log(nil), bad.Logs...)
			bad.Logs[0].TxHash = common.Hash{}
			if err = s.ApplyRange(ctx, []model.Batch{blocks[0], bad}, nil); err == nil {
				t.Fatal("accepted malformed log")
			}
			if head, e := s.Checkpoint(ctx); e != nil || head != nil {
				t.Fatal("partial checkpoint", head, e)
			}
			if err = s.ApplyRange(ctx, blocks, nil); err != nil {
				t.Fatal(err)
			}
			if err = s.Apply(ctx, blocks[1]); err != nil {
				t.Fatal(err)
			}
			check := func(want int) {
				t.Helper()
				err := s.withCompactWriter(ctx, func(w compactWriter) error {
					var n int
					if e := w.row("SELECT count(*) FROM invisi_compact_blocks WHERE deployment=$1", w.key).Scan(&n); e != nil {
						return e
					}
					if n != want {
						return fmt.Errorf("compact count %d, want %d", n, want)
					}
					if want == 0 {
						return nil
					}
					var data []byte
					var size, version int
					if e := w.row(`SELECT c.compact_bytes,c.compact_data,f.version FROM invisi_compact_blocks c JOIN invisi_index_formats f USING(deployment)
 WHERE c.deployment=$1 AND c.block_number=11 AND c.part=0 AND c.parts=1 AND c.event_count=1 AND c.tx_count=1 AND c.oversize=0`, w.key).Scan(&size, &data, &version); e != nil {
						return e
					}
					if len(data) != size || size == 0 || version != compact.IndexVersion {
						return compact.ErrConflict
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			check(1)
			if err = s.Rollback(ctx, 10); err != nil {
				t.Fatal(err)
			}
			check(0)
			if err = s.ApplyRange(ctx, blocks[1:], nil); err != nil {
				t.Fatal(err)
			}
			if err = s.withCompactWriter(ctx, func(w compactWriter) error {
				if e := w.exec("UPDATE invisi_index_formats SET version=4 WHERE deployment=$1", w.key); e != nil {
					return e
				}
				return w.exec("DELETE FROM invisi_compact_blocks WHERE deployment=$1", w.key)
			}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				s.Close()
				s, err = open()
				if err != nil {
					t.Fatal(err)
				}
				check(1)
			}
		})
	}
}

func TestCompactRejectIncompleteSource(t *testing.T) {
	ctx := context.Background()
	s, d, _ := sqliteFixture(t)
	first := model.Batch{Block: model.Block{Number: 10, Hash: common.HexToHash("10")}, CreatedTrees: []uint64{1}}
	if err := s.Apply(ctx, first); !errors.Is(err, errMissingLogs) {
		t.Fatal("accepted missing source logs on write", err)
	}
	if err := s.Import(ctx, sqliteStream([]model.Batch{first}, io.EOF)); !errors.Is(err, errMissingLogs) {
		t.Fatal(err)
	}
	if cp, e := s.Checkpoint(ctx); e != nil || cp != nil {
		t.Fatal("published incomplete snapshot", cp, e)
	}
	if err := s.Apply(ctx, testutil.WithSourceLogs(first, d.Protocol)); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, first); !errors.Is(err, errMissingLogs) {
		t.Fatal("accepted missing logs on duplicate", err)
	}

}

func TestCompactInterruptedUpgrade(t *testing.T) {
	ctx := context.Background()
	s, d, path := sqliteFixture(t)
	// Two pages. An interrupted second page cannot publish a partial migration.
	blocks := make([]model.Batch, 130)
	var parent common.Hash
	for i := range blocks {
		n := d.FromBlock + uint64(i)
		blocks[i].Block = model.Block{Number: n, Hash: common.BigToHash(new(big.Int).SetUint64(n)), ParentHash: parent}
		parent = blocks[i].Block.Hash
		if i == 1 || i == 129 {
			blocks[i] = withSourceLog(blocks[i], d.Protocol)
		}
	}
	if err := s.Import(ctx, sqliteStream(blocks, io.EOF)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.ExecContext(ctx, `UPDATE invisi_index_formats SET version=4;
 DROP TABLE invisi_compact_blocks;
 UPDATE invisi_blocks SET batch=json_remove(batch,'$.logs') WHERE number=139;`); err != nil {
		t.Fatal(err)
	}
	if other, err := OpenSQLite(ctx, path, d); !errors.Is(err, errMissingLogs) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("incomplete v4 log source %v", err)
	}
	var version, count int
	if err := s.pool.QueryRow(ctx, "SELECT version,(SELECT count(*) FROM invisi_compact_blocks) FROM invisi_index_formats").Scan(&version, &count); err != nil || version != 4 || count != 1 {
		t.Fatalf("interrupted migration version=%d count=%d err=%v", version, count, err)
	}
	raw, err := json.Marshal(blocks[129])
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.pool.ExecContext(ctx, "UPDATE invisi_blocks SET batch=?1 WHERE number=139", raw); err != nil {
		t.Fatal(err)
	}
	// Reopening must verify and reuse the committed page, not replay its writes.
	if _, err = s.pool.ExecContext(ctx, `CREATE TRIGGER prevent_duplicate BEFORE INSERT ON invisi_compact_blocks WHEN NEW.block_number=11 BEGIN SELECT RAISE(ABORT,'replayed verified row'); END;`); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenSQLite(ctx, path, d)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if err = restored.pool.QueryRow(ctx, "SELECT version,(SELECT count(*) FROM invisi_compact_blocks) FROM invisi_index_formats").Scan(&version, &count); err != nil || version != compact.IndexVersion || count != 2 {
		t.Fatalf("restored version=%d count=%d err=%v", version, count, err)
	}
}

func TestCompactRejectUnsafeUpgrade(t *testing.T) {
	for name, query := range map[string]string{
		"lost table":      "DROP TABLE invisi_compact_blocks",
		"unknown format":  "DELETE FROM invisi_index_formats",
		"broken chain":    "UPDATE invisi_index_formats SET version=4;DELETE FROM invisi_blocks WHERE number=11",
		"missing logs":    "UPDATE invisi_index_formats SET version=4; UPDATE invisi_blocks SET batch=json_set(batch,'$.createdTrees',json_array(1)) WHERE number=10",
		"bad source hash": "UPDATE invisi_index_formats SET version=4; UPDATE invisi_blocks SET hash=zeroblob(32) WHERE number=10",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, d, path := sqliteFixture(t)
			if err := s.ApplyRange(ctx, headerBatches(), nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.pool.ExecContext(ctx, query); err != nil {
				t.Fatal(err)
			}
			if other, err := OpenSQLite(ctx, path, d); err == nil {
				other.Close()
				t.Fatal("published invalid source")
			}
			if name == "lost table" {
				d.ChainID = "another-deployment"
				if other, err := OpenSQLite(ctx, path, d); err == nil {
					other.Close()
					t.Fatal("another deployment hid missing table")
				}
			}
		})
	}
}

func TestCompactSQLiteAtomicInsertFailure(t *testing.T) {
	ctx := context.Background()
	s, d, _ := sqliteFixture(t)
	if _, err := s.pool.ExecContext(ctx, `CREATE TRIGGER reject_compact BEFORE INSERT ON invisi_compact_blocks BEGIN SELECT RAISE(ABORT,'compact failed'); END;`); err != nil {
		t.Fatal(err)
	}
	blocks := headerBatches()
	blocks[1] = withSourceLog(blocks[1], d.Protocol)
	if err := s.ApplyRange(ctx, blocks, nil); err == nil {
		t.Fatal("ignored compact write failure")
	}
	if cp, err := s.Checkpoint(ctx); err != nil || cp != nil {
		t.Fatal("published raw batch without compact data", cp, err)
	}
}

func TestCompactMigrationRejectsChangedCheckpoint(t *testing.T) {
	ctx := context.Background()
	s, d, _ := sqliteFixture(t)
	blocks := headerBatches()
	blocks[2] = withSourceLog(blocks[2], d.Protocol)
	if err := s.ApplyRange(ctx, blocks, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.ExecContext(ctx, "UPDATE invisi_index_formats SET version=4;DELETE FROM invisi_compact_blocks"); err != nil {
		t.Fatal(err)
	}
	// Replace the last block after encoding, before taking the deployment
	// writer lock. The old event cannot be published on the new branch.
	read := func(ctx context.Context, fn func(compactSnapshot) error) error {
		if err := s.readCompact(ctx, fn); err != nil {
			return err
		}
		if err := s.Rollback(ctx, 11); err != nil {
			return err
		}
		return s.Apply(ctx, model.Batch{Block: model.Block{Number: 12, Hash: common.HexToHash("0x123456"), ParentHash: blocks[1].Block.Hash}})
	}
	if err := migrateCompact(ctx, d, read, s.withCompactWriter); !errors.Is(err, compact.ErrConflict) {
		t.Fatalf("accepted reorg: %v", err)
	}
	var version, count int
	if err := s.pool.QueryRow(ctx, "SELECT version,(SELECT count(*) FROM invisi_compact_blocks) FROM invisi_index_formats").Scan(&version, &count); err != nil || version != 4 || count != 0 {
		t.Fatalf("reorg published version=%d count=%d err=%v", version, count, err)
	}
}
