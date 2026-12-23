package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/model"
)

type compactReadBackend interface {
	compactWriteBackend
	CompactPage(context.Context, compact.Query) (compact.Page, error)
	readCompact(context.Context, func(compactSnapshot) error) error
	SaveFinalizedAnchorAt(context.Context, model.Block, *model.Block) error
}

func seedCompactRange(t *testing.T, driver string) (compactReadBackend, map[uint64]model.Block) {
	t.Helper()
	ctx := context.Background()
	d, open := compactWriteFixture(t, driver)
	backend, err := open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(backend.Close)
	s := backend.(compactReadBackend)
	blocks := map[uint64]model.Block{}
	for n := uint64(10); n < 20; n++ {
		block := model.Block{Number: n, Hash: common.Hash{byte(n)}, ParentHash: blocks[n-1].Hash, Timestamp: n + 500}
		b := model.Batch{Block: block}
		if n%2 == 0 {
			b.Logs = []types.Log{}
		}
		if n == 12 || n == 17 {
			b = withSourceLog(b, d.Protocol)
		}
		if err := s.Apply(ctx, b); err != nil {
			t.Fatal(err)
		}
		blocks[n] = block
	}
	// Exercise pinned pages and fragments above the finalized prefix.
	tip := blocks[19]
	if err := s.SaveFinalizedAnchorAt(ctx, blocks[11], &tip); err != nil {
		t.Fatal(err)
	}
	return s, blocks
}

func TestCompactPageRequiresAcceptedAnchor(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s := openRangeBackend(t, driver).(compactReadBackend)
			blocks := headerBatches()
			if err := s.ApplyRange(ctx, blocks, nil); err != nil {
				t.Fatal(err)
			}
			tip := blocks[2].Block
			q := compact.Query{FromBlock: 10, ToBlock: tip.Number, Direction: "forward", BlockHash: tip.Hash}
			reject := func(want error) {
				t.Helper()
				page, err := s.CompactPage(ctx, q)
				if !errors.Is(err, want) || page.Covered != nil || page.Next != nil || len(page.Blocks) > 0 {
					t.Fatalf("got %+v %v, want %v", page, err, want)
				}
			}
			reject(compact.ErrNotReady) // No accepted anchor yet.
			if err := s.SaveFinalizedAnchorAt(ctx, blocks[0].Block, &tip); err != nil {
				t.Fatal(err)
			}
			if page, err := s.CompactPage(ctx, q); err != nil || page.Covered == nil ||
				*page.Covered != (compact.Covered{From: 10, Through: tip.Number, EndHash: tip.Hash}) || len(page.Blocks) != 0 {
				t.Fatal("missing indexed empty range", page, err)
			}
			// A valid indexed endpoint cannot excuse a finalized hash on another branch.
			bad := blocks[1].Block
			bad.Hash = common.Hash{1}
			if err := s.SaveFinalizedAnchor(ctx, bad); err != nil {
				t.Fatal(err)
			}
			reject(compact.ErrConflict)
			// Simulate an invalid stored anchor ahead of the checkpoint.
			if err := s.SaveFinalizedAnchor(ctx, model.Block{Number: tip.Number + 1, Hash: common.Hash{1}}); err != nil {
				t.Fatal(err)
			}
			reject(compact.ErrConflict)
		})
	}
}

func TestCompactReadAllIntervals(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, blocks := seedCompactRange(t, driver)
			for lo := uint64(10); lo < 20; lo++ {
				for hi := lo; hi < 20; hi++ {
					for _, dir := range []string{"forward", "backward"} {
						q := compact.Query{FromBlock: lo, ToBlock: hi, Direction: dir, BlockHash: blocks[hi].Hash}
						p, err := s.CompactPage(ctx, q)
						if err != nil || p.Covered == nil || *p.Covered != (compact.Covered{From: lo, Through: hi, EndHash: q.BlockHash}) || p.Next != nil || p.Blocks == nil {
							t.Fatalf("%+v coverage %v: %v", q, p.Covered, err)
						}
						var got, want []uint64
						for _, h := range []uint64{12, 17} {
							if h >= lo && h <= hi {
								want = append(want, h)
							}
						}
						if dir == "backward" {
							slices.Reverse(want)
						}
						for _, raw := range p.Blocks {
							var b struct{ Height uint64 }
							if err = json.Unmarshal(raw, &b); err != nil {
								t.Fatal(err)
							}
							got = append(got, b.Height)
						}
						if !slices.Equal(got, want) {
							t.Fatalf("%+v got %v, want %v", q, got, want)
						}
					}
				}
			}
			q := compact.Query{FromBlock: 10, ToBlock: 19, Direction: "forward", BlockHash: blocks[18].Hash}
			expect := func(want error) {
				t.Helper()
				p, err := s.CompactPage(ctx, q)
				if !errors.Is(err, want) || p.Covered != nil || p.Next != nil || len(p.Blocks) > 0 {
					t.Fatalf("got %+v %v, expected %v", p, err, want)
				}
			}
			expect(compact.ErrAnchor)
			q.BlockHash = blocks[19].Hash
			if err := s.withCompactWriter(ctx, func(w compactWriter) error {
				return w.exec("DELETE FROM invisi_compact_blocks WHERE deployment=$1 AND block_number=12", w.key)
			}); err != nil {
				t.Fatal(err)
			}
			expect(compact.ErrConflict)
			q.FromBlock = 18
			if err := s.MarkFinalityConflict(ctx); err != nil {
				t.Fatal(err)
			}
			expect(compact.ErrConflict)
		})
	}
}

// Use the real encoder's block shape with padded transaction data to exercise
// byte decisions independently of ABI-specific limits on individual fields.
func TestCompactFragmentCoverage(t *testing.T) {
	ctx := context.Background()
	s, blocks := seedCompactRange(t, "sqlite")
	err := s.withCompactWriter(ctx, func(w compactWriter) error {
		if err := w.exec("DELETE FROM invisi_compact_blocks WHERE deployment=$1", w.key); err != nil {
			return err
		}
		var parts []compact.Part
		for i := 0; i < 3; i++ {
			raw := []byte(fmt.Sprintf(`{"height":12,"hash":"%s","part":%d,"parts":3,"transactions":[{"changes":[{"data":"%s"}]}]}`, blocks[12].Hash.Hex(), i, strings.Repeat("x", compact.TargetBytes/2)))
			parts = append(parts, compact.Part{Part: i, Parts: 3, TxCount: 1, EventCount: 1, Bytes: len(raw), Data: raw})
		}
		if err := w.insertParts(12, parts); err != nil {
			return err
		}
		return w.insertParts(17, []compact.Part{{Parts: 1, TxCount: 1, EventCount: 1, Bytes: compact.HardBytes, Oversize: true}})
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"forward", "backward"} {
		q := compact.Query{FromBlock: 10, ToBlock: 16, Direction: dir, BlockHash: blocks[16].Hash}
		for i := 0; i < 3; i++ {
			p, err := s.CompactPage(ctx, q)
			if err != nil || len(p.Blocks) != 1 || p.Anchor != (compact.Anchor{Height: q.ToBlock, Hash: q.BlockHash}) {
				t.Fatalf("%s %d: blocks %d, anchor %+v, %v", dir, i, len(p.Blocks), p.Anchor, err)
			}
			var b struct{ Part int }
			if err = json.Unmarshal(p.Blocks[0], &b); err != nil || b.Part != i {
				t.Fatal(b, err)
			}
			if i < 2 {
				if p.Next == nil || *p.Next != (compact.Position{Height: 12, Part: i + 1}) {
					t.Fatal("bad continuation", p.Next)
				}
			} else if p.Next != nil {
				t.Fatal("unnecessary continuation")
			}
			if i == 1 {
				if p.Covered != nil {
					t.Fatal("unfinished height covered")
				}
			} else {
				lo, hi := uint64(10), uint64(11)
				if i == 2 {
					lo, hi = 12, 16
				}
				if dir == "backward" {
					if i == 2 {
						lo, hi = 10, 12
					} else {
						lo, hi = 13, 16
					}
				}
				if p.Covered == nil || *p.Covered != (compact.Covered{From: lo, Through: hi, EndHash: blocks[hi].Hash}) {
					t.Fatalf("%s part %d: %v", dir, i, p.Covered)
				}
			}
			q.Next = p.Next
		}
		q.FromBlock, q.ToBlock, q.BlockHash = 15, 19, blocks[19].Hash
		p, err := s.CompactPage(ctx, q)
		if err != nil || p.Covered == nil || p.Next == nil || p.Next.Height != 17 || len(p.Blocks) != 0 || (dir == "forward" && p.Covered.Through != 16) || (dir == "backward" && p.Covered.From != 18) {
			t.Fatal("oversize prefix", p.Covered, p.Next, err)
		}
		q.Next = p.Next
		if p, err = s.CompactPage(ctx, q); !errors.Is(err, compact.ErrOversize) || p.Covered != nil {
			t.Fatal("oversize height skipped", err)
		}
	}
}

func TestCompactPageRechecksSnapshot(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		for _, mode := range []string{"advance-before", "advance", "conflict", "migration"} {
			t.Run(driver+"/"+mode, func(t *testing.T) {
				ctx := context.Background()
				s, blocks := seedCompactRange(t, driver)
				observed := blocks[19]
				q := compact.Query{FromBlock: 10, ToBlock: 19, Direction: "forward", BlockHash: observed.Hash}
				snapshots := 0
				read := func(ctx context.Context, inspect func(compactSnapshot) error) error {
					snapshots++
					// A normal advance before or between the snapshots must
					// never invalidate an unchanged indexed endpoint.
					if (mode == "advance-before" && snapshots == 1) || (mode != "advance-before" && snapshots == 2) {
						if mode == "migration" {
							if err := s.withCompactWriter(ctx, func(w compactWriter) error {
								return w.exec("UPDATE invisi_index_formats SET version=4 WHERE deployment=$1", w.key)
							}); err != nil {
								return err
							}
						} else if mode == "conflict" {
							if err := s.MarkFinalityConflict(ctx); err != nil {
								return err
							}
						} else {
							next := model.Block{Number: 20, Hash: common.Hash{20}, ParentHash: observed.Hash, Timestamp: observed.Timestamp + 1}
							if err := s.Apply(ctx, model.Batch{Block: next}); err != nil {
								return err
							}
							if err := s.SaveFinalizedAnchorAt(ctx, next, &next); err != nil {
								return err
							}
						}
					}
					return s.readCompact(ctx, inspect)
				}
				page, err := readCompactPage(ctx, read, 10, q)
				if snapshots != 2 {
					t.Fatal("page endpoints not rechecked", err)
				}
				if mode == "migration" || mode == "conflict" {
					want := compact.ErrConflict
					if mode == "migration" {
						want = compact.ErrNotReady
					}
					if !errors.Is(err, want) || page.Covered != nil || len(page.Blocks) > 0 {
						t.Fatal("released page after fence", err)
					}
				} else if err != nil || page.Covered == nil || page.Covered.Through != 19 || len(page.Blocks) != 2 {
					t.Fatal("normal advance interrupted page", err)
				}
			})
		}
	}
}

func TestCompactPageBudgets(t *testing.T) {
	// Include the separator between two fragments and reserve the envelope.
	for _, extra := range []int{0, 1} {
		p := compactPlan{bytes: compact.EnvelopeBytes}
		if !p.add(compactMeta{size: 256, events: 1}) {
			t.Fatal("first fragment rejected")
		}
		bytesLeft := compact.TargetBytes - p.bytes - 1
		if p.add(compactMeta{size: bytesLeft + extra, events: 1}) != (extra == 0) {
			t.Fatal("incorrect byte boundary")
		}
	}
	p := compactPlan{bytes: compact.EnvelopeBytes}
	if !p.add(compactMeta{size: compact.TargetBytes + 1, events: 1}) || p.add(compactMeta{size: 1, events: 1}) {
		t.Fatal("large height must travel alone")
	}
	p = compactPlan{bytes: compact.EnvelopeBytes}
	if !p.add(compactMeta{size: 1, events: compact.MaxEvents}) || p.add(compactMeta{size: 1, events: 1}) {
		t.Fatal("event limit")
	}
	p = compactPlan{bytes: compact.EnvelopeBytes}
	for i := 0; i <= compact.MaxParts; i++ {
		if p.add(compactMeta{size: 128, events: 1}) != (i < compact.MaxParts) {
			t.Fatal("fragment limit", i)
		}
	}
}
