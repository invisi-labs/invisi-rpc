package storage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/invisi-labs/invisi-rpc/internal/compact"
)

func TestCompactAutoRange(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s := openRangeBackend(t, driver).(compactReadBackend)
			blocks := headerBatches()
			// Height 10 is finalized, 11 has a change, 12 is empty, 13 is unknown.
			blocks[1] = withSourceLog(blocks[1], testProtocolAddress)
			if err := s.ApplyRange(ctx, blocks, nil); err != nil {
				t.Fatal(err)
			}
			reject := func(q compact.Query, want error) {
				t.Helper()
				p, err := s.CompactPage(ctx, q)
				if !errors.Is(err, want) || p.Covered != nil || p.Next != nil || len(p.Blocks) != 0 {
					t.Fatalf("%+v got %+v, %v, want %v", q, p, err, want)
				}
			}
			wait := compact.Query{FromBlock: 12, ToBlock: 13, Direction: "backward"}
			reject(wait, compact.ErrNotReady)
			if err := s.SaveFinalizedAnchorAt(ctx, blocks[0].Block, &blocks[2].Block); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{"forward", "backward"} {
				for lo := uint64(10); lo <= 13; lo++ {
					for hi := lo; hi <= 13; hi++ {
						q := compact.Query{FromBlock: lo, ToBlock: hi, Direction: dir}
						p, err := s.CompactPage(ctx, q)
						end := min(hi, 12)
						hash := blocks[end-10].Block.Hash
						if err != nil || p.Anchor != (compact.Anchor{Height: end, Hash: hash}) || p.Next != nil || p.Blocks == nil {
							t.Fatalf("%+v inconsistent page %+v, %v", q, p, err)
						}
						if lo > end {
							if p.Covered != nil || len(p.Blocks) != 0 {
								t.Fatalf("%+v unverified interval was covered: %+v", q, p)
							}
							continue
						}
						if p.Covered == nil || *p.Covered != (compact.Covered{From: lo, Through: end, EndHash: hash}) {
							t.Fatalf("%+v unexpected coverage %+v", q, p.Covered)
						}
						if lo > 11 || end < 11 {
							if len(p.Blocks) != 0 {
								t.Fatal("empty interval returned changes")
							}
							continue
						}
						var b struct{ Height uint64 }
						if len(p.Blocks) != 1 || json.Unmarshal(p.Blocks[0], &b) != nil || b.Height != 11 {
							t.Fatalf("%+v wrong changes %s", q, p.Blocks)
						}
					}
				}
			}
			reject(compact.Query{FromBlock: 10, ToBlock: 13, Direction: "forward", BlockHash: blocks[2].Block.Hash}, compact.ErrNotReady)
			reject(compact.Query{FromBlock: 10, ToBlock: 12, Direction: "forward", Next: &compact.Position{Height: 11}}, compact.ErrAnchor)
			if err := s.MarkFinalityConflict(ctx); err != nil {
				t.Fatal(err)
			}
			reject(wait, compact.ErrConflict)
		})
	}
}

func TestCompactAutoSnapshotAdvance(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		for _, dir := range []string{"forward", "backward"} {
			t.Run(driver+"/"+dir, func(t *testing.T) {
				ctx := context.Background()
				s := openRangeBackend(t, driver).(compactReadBackend)
				blocks := headerBatches()
				blocks[2] = withSourceLog(blocks[2], testProtocolAddress)
				if err := s.ApplyRange(ctx, blocks[:2], nil); err != nil {
					t.Fatal(err)
				}
				first, tip := blocks[1].Block, blocks[2].Block
				if err := s.SaveFinalizedAnchorAt(ctx, blocks[0].Block, &first); err != nil {
					t.Fatal(err)
				}
				snapshots := 0
				read := func(ctx context.Context, inspect func(compactSnapshot) error) error {
					snapshots++
					if snapshots == 2 {
						if err := s.Apply(ctx, blocks[2]); err != nil {
							return err
						}
					}
					return s.readCompact(ctx, inspect)
				}
				q := compact.Query{FromBlock: 10, ToBlock: 13, Direction: dir}
				p, err := readCompactPage(ctx, read, 10, q)
				if err != nil || snapshots != 2 || p.Anchor != (compact.Anchor{Height: 11, Hash: first.Hash}) ||
					p.Covered == nil || *p.Covered != (compact.Covered{From: 10, Through: 11, EndHash: first.Hash}) || len(p.Blocks) != 0 {
					t.Fatalf("advance changed first snapshot: %+v, %v", p, err)
				}
				q.FromBlock = p.Covered.Through + 1
				p, err = s.CompactPage(ctx, q)
				if err != nil || p.Covered == nil || *p.Covered != (compact.Covered{From: 12, Through: 12, EndHash: tip.Hash}) || len(p.Blocks) != 1 {
					t.Fatalf("newly indexed change was skipped: %+v, %v", p, err)
				}
			})
		}
	}
}

func TestCompactAutoSnapshotRollback(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		for _, mode := range []string{"rollback", "replace"} {
			t.Run(driver+"/"+mode, func(t *testing.T) {
				ctx := context.Background()
				s := openRangeBackend(t, driver).(compactReadBackend)
				blocks := headerBatches()
				blocks[2] = withSourceLog(blocks[2], testProtocolAddress)
				if err := s.ApplyRange(ctx, blocks, nil); err != nil {
					t.Fatal(err)
				}
				old := blocks[2].Block
				if err := s.SaveFinalizedAnchorAt(ctx, blocks[0].Block, &old); err != nil {
					t.Fatal(err)
				}

				// Change the unfinalized branch after the page is built but before
				// its endpoint is rechecked. The new branch has no changes.
				head := blocks[1].Block
				want := compact.ErrNotReady
				snapshots := 0
				read := func(ctx context.Context, inspect func(compactSnapshot) error) error {
					snapshots++
					if snapshots == 2 {
						if err := s.Rollback(ctx, head.Number); err != nil {
							return err
						}
						if mode == "replace" {
							fork := headerBatches()[2]
							fork.Header.Extra = []byte("fork")
							fork.Block.Hash = fork.Header.Hash()
							if err := s.Apply(ctx, fork); err != nil {
								return err
							}
							head, want = fork.Block, compact.ErrAnchor
						}
					}
					return s.readCompact(ctx, inspect)
				}
				q := compact.Query{FromBlock: 11, ToBlock: 13, Direction: "forward"}
				p, err := readCompactPage(ctx, read, 10, q)
				if snapshots != 2 || !errors.Is(err, want) || p.Covered != nil || p.Next != nil || len(p.Blocks) != 0 {
					t.Fatalf("stale page: %+v, %v, want %v", p, err, want)
				}
				p, err = s.CompactPage(ctx, q)
				if err != nil || p.Anchor != (compact.Anchor{Height: head.Number, Hash: head.Hash}) ||
					p.Covered == nil || *p.Covered != (compact.Covered{From: 11, Through: head.Number, EndHash: head.Hash}) ||
					p.Next != nil || len(p.Blocks) != 0 {
					t.Fatalf("incorrect page on new branch: %+v, %v", p, err)
				}
				q.ToBlock, q.BlockHash, q.Next = old.Number, old.Hash, &compact.Position{Height: 12}
				if p, err = s.CompactPage(ctx, q); !errors.Is(err, want) || p.Covered != nil || p.Next != nil || len(p.Blocks) != 0 {
					t.Fatalf("stale continuation: %+v, %v, want %v", p, err, want)
				}
			})
		}
	}
}
