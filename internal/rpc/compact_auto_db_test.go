package rpc

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/model"
	"github.com/invisi-labs/invisi-rpc/internal/storage"
	"github.com/invisi-labs/invisi-rpc/internal/testutil"
)

// The first requests extend beyond both the checkpoint (17) and the accepted
// anchor (16). The two cursors must keep serving [10,16] when both advance,
// leaving exactly [17,19] for the next round, including the events at its ends.
func TestCompactAutoRangeAcrossHeadAdvance(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			dep := model.Deployment{
				ChainID: strconv.FormatInt(time.Now().UnixNano(), 10), Protocol: common.Address{1}, FromBlock: 10,
				Registry: &model.ContractDeployment{Address: common.Address{2}, RuntimeCodeHash: common.Hash{3}, FromBlock: 10},
			}
			var db interface {
				storage.Backend
				SaveFinalizedAnchorAt(context.Context, model.Block, *model.Block) error
			}
			var err error
			if driver == "sqlite" {
				db, err = storage.OpenSQLite(ctx, filepath.Join(t.TempDir(), "events.db"), dep)
			} else {
				url := os.Getenv("TEST_DATABASE_URL")
				if url == "" {
					t.Skip("TEST_DATABASE_URL is not set")
				}
				db, err = storage.OpenPostgres(ctx, url, dep)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			api, err := New(db, dep, "1")
			if err != nil {
				t.Fatal(err)
			}
			handler, err := HTTPHandler(api)
			if err != nil {
				t.Fatal(err)
			}
			var blocks [20]model.Block
			advance := func(from, tip, anchor uint64) {
				t.Helper()
				for n := from; n <= tip; n++ {
					blocks[n] = model.Block{Number: n, Hash: common.Hash{byte(n)}, ParentHash: blocks[n-1].Hash, Timestamp: n}
					batch := model.Batch{Block: blocks[n]}
					switch n {
					case 12, 15, 17, 19:
						key := []byte{byte(n)}
						if n == 12 {
							// Hex encoding forces a page boundary between 12 and 15.
							key = make([]byte, compact.TargetBytes/2)
						}
						batch.Registrations = []model.RegistrationUpdate{{
							WalletIdentity: common.Address{4}, ViewingPublicKey: key, ClueKey: common.Hash{5}, Nonce: n, LogIndex: 1,
						}}
						batch = testutil.WithSourceLogs(batch, dep.Registry.Address)
					}
					if err := db.Apply(ctx, batch); err != nil {
						t.Fatal(err)
					}
				}
				if err := db.SaveFinalizedAnchorAt(ctx, blocks[anchor], &blocks[tip]); err != nil {
					t.Fatal(err)
				}
			}

			// Query through the public JSON-RPC handler. A resume repeats the
			// original end height and omits blockHash just like the first page.
			read := func(dir string, from uint64, cursor *string, lo, hi uint64, more bool, events ...uint64) *string {
				t.Helper()
				req := map[string]any{"fromBlock": from, "toBlock": 19, "direction": dir}
				if cursor != nil {
					req["cursor"] = *cursor
				}
				reply := call(t, handler, "invisi_getEvents", []any{req}, "")
				if reply.Error != nil {
					t.Fatalf("%s [%d,19]: %+v", dir, from, reply.Error)
				}
				var page EventsPage
				if err := json.Unmarshal(reply.Result, &page); err != nil {
					t.Fatal(err)
				}
				want := compact.Covered{From: lo, Through: hi, EndHash: blocks[hi].Hash}
				if page.Direction != dir || page.Covered == nil || *page.Covered != want || (page.NextCursor != nil) != more {
					t.Fatalf("%s got coverage %+v, more=%t, want %+v, more=%t", dir, page.Covered, page.NextCursor != nil, want, more)
				}
				if len(page.Blocks) != len(events) {
					t.Fatalf("%s [%d,%d]: got %d blocks, want %v", dir, lo, hi, len(page.Blocks), events)
				}
				for i, n := range events {
					var b struct {
						Height       uint64
						Hash         common.Hash
						Transactions []struct {
							TxHash  common.Hash
							Changes []struct {
								LogIndex uint
								Name     string
							}
						}
					}
					if err := json.Unmarshal(page.Blocks[i], &b); err != nil {
						t.Fatal(err)
					}
					if b.Height != n || b.Hash != blocks[n].Hash || len(b.Transactions) != 1 || b.Transactions[0].TxHash != b.Hash {
						t.Fatalf("%s: expected transaction at height %d, got %+v", dir, n, b)
					}
					if changes := b.Transactions[0].Changes; len(changes) != 1 || changes[0].LogIndex != 1 || changes[0].Name != "ReceivingKeysSet" {
						t.Fatalf("%s: wrong changes at %d: %+v", dir, n, changes)
					}
				}
				return page.NextCursor
			}

			advance(10, 17, 16)
			forward := read("forward", 10, nil, 10, 14, true, 12)
			backward := read("backward", 10, nil, 13, 16, true, 15)
			advance(18, 19, 19)
			read("forward", 10, forward, 15, 16, false, 15)
			read("backward", 10, backward, 10, 12, false, 12)
			read("forward", 17, nil, 17, 19, false, 17, 19)
			read("backward", 17, nil, 17, 19, false, 19, 17)
		})
	}
}
