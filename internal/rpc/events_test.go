package rpc

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/invisi-labs/invisi-rpc/internal/compact"
	"github.com/invisi-labs/invisi-rpc/internal/finality"
	"github.com/invisi-labs/invisi-rpc/internal/model"
)

type compactFake struct {
	*fakeBackend
	page         func(compact.Query) (compact.Page, error)
	reads, pages int
}

func (s *compactFake) CompactPage(_ context.Context, q compact.Query) (compact.Page, error) {
	s.pages++
	var page compact.Page
	var err error
	if s.page != nil {
		page, err = s.page(q)
	} else {
		page.Covered = &compact.Covered{From: q.FromBlock, Through: q.ToBlock, EndHash: q.BlockHash}
	}
	if page.Anchor == (compact.Anchor{}) {
		page.Anchor = compact.Anchor{Height: q.ToBlock, Hash: q.BlockHash}
	}
	return page, err
}

// Event queries must never sample the live status and note reader.
func (s *compactFake) Read(context.Context) finality.Snapshot {
	s.reads++
	return finality.Unavailable()
}

func compactServer(t *testing.T) (*API, *compactFake, http.Handler, EventsRequest) {
	t.Helper()
	base, r := anchor()
	s := &compactFake{fakeBackend: base}
	api, err := New(s, model.Deployment{ChainID: "97", Protocol: common.HexToAddress("1")}, "1")
	if err != nil {
		t.Fatal(err)
	}
	api.Finality = s
	t.Cleanup(func() {
		if s.reads != 0 {
			t.Errorf("compact queries sampled upstream finality %d times", s.reads)
		}
	})
	h, err := HTTPHandler(api)
	if err != nil {
		t.Fatal(err)
	}
	return api, s, h, EventsRequest{FromBlock: r.FromBlock, ToBlock: r.ToBlock, BlockHash: r.BlockHash, Direction: "forward"}
}

func TestCompactEventsEmptyRangeAndLimits(t *testing.T) {
	api, s, h, r := compactServer(t)
	for _, direction := range []string{"forward", "backward"} {
		for _, n := range []uint64{1, 100_000, 1_000_000, 1_000_001} {
			r.FromBlock, r.ToBlock, r.Direction = 0, n-1, direction
			reply := call(t, h, "invisi_getEvents", []any{r}, "")
			if n > 1_000_000 {
				if reply.Error == nil || reply.Error.Code != -32602 {
					t.Fatalf("accepted %d heights", n)
				}
				continue
			}
			var got EventsPage
			var fields map[string]json.RawMessage
			if reply.Error != nil || json.Unmarshal(reply.Result, &got) != nil || json.Unmarshal(reply.Result, &fields) != nil {
				t.Fatalf("request %+v: %+v", r, reply.Error)
			}
			expected := compact.Covered{From: r.FromBlock, Through: r.ToBlock, EndHash: r.BlockHash}
			if len(fields) != 7 || string(fields["nextCursor"]) != "null" || string(fields["blocks"]) != "[]" || fields["range"] != nil ||
				got.CompactVersion != 1 || got.ChainID != "97" || got.ProtocolAddress != api.Deployment.Protocol || got.Direction != r.Direction ||
				got.Covered == nil || *got.Covered != expected {
				t.Fatalf("unexpected empty page: %s", reply.Result)
			}
		}
	}
	if s.eventReads+s.blockReads != 0 || s.pages != 6 {
		t.Fatalf("unexpected reads: %+v", s)
	}
}

func TestCompactEventsStrictRequest(t *testing.T) {
	a, s, h, r := compactServer(t)
	a.Deployment.FromBlock = 8
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"null", "[]", "{}", `{"fromBlock":null}`,
		strings.Replace(string(raw), `"fromBlock":8,`, "", 1),
		strings.Replace(string(raw), `"fromBlock":8`, `"fromBlock":null`, 1),
		strings.Replace(string(raw), `"fromBlock":8`, `"fromBlock":8,"fromBlock":8`, 1),
		strings.Replace(string(raw), `"toBlock":10`, `"toBlock":10.0`, 1),
		strings.Replace(string(raw), "direction", "Direction", 1),
		strings.Replace(string(raw), r.BlockHash.Hex(), common.Hash{}.Hex(), 1),
		strings.Replace(string(raw), `"`+r.BlockHash.Hex()+`"`, "null", 1),
		strings.Replace(string(raw), r.BlockHash.Hex(), "", 1),
		`{"blockHash":"` + r.BlockHash.Hex() + `",` + string(raw[1:]),
		`{"view":true,` + string(raw[1:]),
		`{"cursor":"",` + string(raw[1:]),
		`{"cursor":null,` + string(raw[1:]),
	} {
		reply := call(t, h, "invisi_getEvents", []any{json.RawMessage(bad)}, "")
		if reply.Error == nil || reply.Error.Code != -32602 {
			t.Fatalf("bad request %s: %+v", bad, reply.Error)
		}
	}
	for _, bad := range []EventsRequest{
		{FromBlock: 7, ToBlock: 9, BlockHash: r.BlockHash, Direction: "forward"},
		{FromBlock: 10, ToBlock: 9, BlockHash: r.BlockHash, Direction: "backward"},
		{FromBlock: 8, ToBlock: 9, BlockHash: r.BlockHash, Direction: "reverse"},
		{FromBlock: compact.MaxSafeInteger, ToBlock: compact.MaxSafeInteger + 1, BlockHash: r.BlockHash, Direction: "forward"},
	} {
		reply := call(t, h, "invisi_getEvents", []any{bad}, "")
		if reply.Error == nil || reply.Error.Code != -32602 {
			t.Fatalf("bad request %+v: %+v", bad, reply.Error)
		}
	}
	if s.pages != 0 {
		t.Fatal("invalid request reached storage")
	}
	a.Deployment.Registry = &model.ContractDeployment{Address: common.HexToAddress("2"), FromBlock: 7}
	r.FromBlock = 7
	if reply := call(t, h, "invisi_getEvents", []any{r}, ""); reply.Error != nil {
		t.Fatal("registry interval rejected", reply.Error)
	}
}

func TestCompactEventsCursorScopeAndResume(t *testing.T) {
	a, s, h, r := compactServer(t)
	a.CompactCursorKey = [32]byte{42}
	r.Direction = "backward"
	pos := compact.Position{Height: 10, Part: 1}
	s.page = func(q compact.Query) (compact.Page, error) {
		if q.Next == nil {
			return compact.Page{Blocks: []json.RawMessage{json.RawMessage(`{"height":10,"part":0,"parts":2}`)}, Next: &pos}, nil
		}
		if *q.Next != pos {
			return compact.Page{}, compact.ErrAnchor
		}
		return compact.Page{Blocks: []json.RawMessage{json.RawMessage(`{"height":10,"part":1,"parts":2}`)}, Covered: &compact.Covered{From: 8, Through: 10, EndHash: r.BlockHash}}, nil
	}
	reply := call(t, h, "invisi_getEvents", []any{r}, "")
	var page EventsPage
	if reply.Error != nil || json.Unmarshal(reply.Result, &page) != nil || page.NextCursor == nil || *page.NextCursor == "" ||
		!strings.Contains(string(reply.Result), `"covered":null`) || len(page.Blocks) != 1 {
		t.Fatalf("missing continuation: %s %+v", reply.Result, reply.Error)
	}
	r.Cursor = *page.NextCursor
	reject := func(changed EventsRequest) {
		t.Helper()
		reply := call(t, h, "invisi_getEvents", []any{changed}, "")
		if reply.Error == nil || reply.Error.Code != -32102 || s.pages != 1 {
			t.Fatalf("cursor unexpectedly accepted: %+v %+v", changed, reply.Error)
		}
	}
	for _, mutate := range []func(*EventsRequest){
		func(x *EventsRequest) { x.FromBlock-- },
		func(x *EventsRequest) { x.ToBlock-- },
		func(x *EventsRequest) { x.BlockHash = common.HexToHash("dead") },
		func(x *EventsRequest) { x.Direction = "forward" },
		func(x *EventsRequest) { x.Cursor = "bad" },
		func(x *EventsRequest) {
			x.Cursor = x.Cursor[:32] + "-" + x.Cursor[33:]
			if x.Cursor == r.Cursor {
				x.Cursor = x.Cursor[:32] + "_" + x.Cursor[33:]
			}
		},
	} {
		changed := r
		mutate(&changed)
		reject(changed)
	}
	a.Deployment.Registry = &model.ContractDeployment{Address: common.HexToAddress("9")}
	reject(r)
	a.Deployment.Registry = nil
	a.CompactCursorKey[1] = 1
	reject(r)
	// Another replica with the original shared key can continue at a newer tip.
	replica := *a
	replica.CompactCursorKey[1] = 0
	other, err := HTTPHandler(&replica)
	if err != nil {
		t.Fatal(err)
	}
	s.head = &model.Block{Number: 11, Hash: common.HexToHash("1235")}
	reply = call(t, other, "invisi_getEvents", []any{r}, "")
	if reply.Error != nil || json.Unmarshal(reply.Result, &page) != nil || page.NextCursor != nil || page.Covered == nil || page.Covered.From != 8 || s.pages != 2 {
		t.Fatalf("resume failed: %s %+v", reply.Result, reply.Error)
	}
}

func TestCompactEventsFinalityAndErrors(t *testing.T) {
	a, s, h, r := compactServer(t)
	check := func(want int) {
		t.Helper()
		got := call(t, h, "invisi_getEvents", []any{r}, "")
		if got.Error == nil || got.Error.Code != want || got.Error.Message != "Request rejected" || got.Result != nil {
			t.Fatalf("want error %d, got %+v", want, got.Error)
		}
	}
	var health error
	a.IndexHealth = func() error { return health }
	health = compact.ErrNotReady
	check(-32101)
	health = compact.ErrConflict
	check(-32104)
	if s.pages != 0 {
		t.Fatal("queried history while indexer was unhealthy")
	}
	health = nil
	for err, code := range map[error]int{
		compact.ErrNotReady: -32101, compact.ErrAnchor: -32102, compact.ErrOversize: -32103, compact.ErrConflict: -32104,
		privateNodeError{-32103}: -32000,
	} {
		s.page = func(compact.Query) (compact.Page, error) { return compact.Page{}, err }
		check(code)
	}
	covered := &compact.Covered{From: 8, Through: 10, EndHash: r.BlockHash}
	// Reject even a well-formed page if the indexer detects a regression
	// or conflict after the first health check.
	for err, code := range map[error]int{compact.ErrNotReady: -32101, compact.ErrConflict: -32104, model.ErrFinalityConflict: -32104} {
		s.page = func(compact.Query) (compact.Page, error) {
			health = err
			return compact.Page{Covered: covered}, nil
		}
		check(code)
		health = nil
	}
	for _, page := range []compact.Page{
		{}, {Next: &compact.Position{Height: 8}}, {Covered: covered, Next: &compact.Position{Height: 10}},
		{Covered: &compact.Covered{From: 8, Through: 9, EndHash: common.HexToHash("abc")}},
		{Covered: covered, Blocks: []json.RawMessage{json.RawMessage(`"` + strings.Repeat("x", compact.HardBytes) + `"`)}},
	} {
		s.page = func(compact.Query) (compact.Page, error) { return page, nil }
		check(-32104)
	}
}

func TestCompactEventsEmptyPrefixBeforeOversize(t *testing.T) {
	_, s, h, r := compactServer(t)
	for _, direction := range []string{"forward", "backward"} {
		r.Direction, r.Cursor = direction, ""
		s.page = func(q compact.Query) (compact.Page, error) {
			if q.Next != nil {
				if q.Next.Height != 9 || q.Next.Part != 0 {
					return compact.Page{}, compact.ErrConflict
				}
				return compact.Page{}, compact.ErrOversize
			}
			bound := &compact.Covered{From: 8, Through: 8, EndHash: common.HexToHash("1232")}
			if direction == "backward" {
				bound = &compact.Covered{From: 10, Through: 10, EndHash: r.BlockHash}
			}
			return compact.Page{Covered: bound, Next: &compact.Position{Height: 9}}, nil
		}
		reply := call(t, h, "invisi_getEvents", []any{r}, "")
		var page EventsPage
		if reply.Error != nil || json.Unmarshal(reply.Result, &page) != nil || page.NextCursor == nil ||
			page.Covered == nil || page.Covered.From != page.Covered.Through || len(page.Blocks) != 0 {
			t.Fatalf("missing empty prefix: %s %+v", reply.Result, reply.Error)
		}
		r.Cursor = *page.NextCursor
		reply = call(t, h, "invisi_getEvents", []any{r}, "")
		if reply.Error == nil || reply.Error.Code != -32103 || reply.Result != nil {
			t.Fatalf("oversize not surfaced at blocked height: %s %+v", reply.Result, reply.Error)
		}
	}
}

func TestCompactAutomaticCursorPinsFragmentAndEndpoint(t *testing.T) {
	for _, dir := range []string{"forward", "backward"} {
		t.Run(dir, func(t *testing.T) {
			_, s, h, r := compactServer(t)
			end := compact.Anchor{Height: r.ToBlock, Hash: r.BlockHash}
			r.Direction, r.ToBlock, r.BlockHash = dir, 100, common.Hash{}
			first := r.FromBlock
			if dir == "backward" {
				first = end.Height
			}
			pos := compact.Position{Height: first, Part: 1}
			s.page = func(q compact.Query) (compact.Page, error) {
				if q.Next == nil {
					if q.ToBlock != r.ToBlock || q.BlockHash != (common.Hash{}) {
						t.Fatalf("incorrect automatic request %+v", q)
					}
					return compact.Page{Anchor: end, Blocks: []json.RawMessage{json.RawMessage(`{"part":0}`)}, Next: &pos}, nil
				}
				if q.ToBlock != end.Height || q.BlockHash != end.Hash || *q.Next != pos {
					t.Fatalf("lost pinned endpoint or next fragment: %+v", q)
				}
				c := compact.Covered{From: r.FromBlock, Through: end.Height, EndHash: end.Hash}
				return compact.Page{Anchor: end, Blocks: []json.RawMessage{json.RawMessage(`{"part":1}`)}, Covered: &c}, nil
			}
			reply := call(t, h, "invisi_getEvents", []any{r}, "")
			var page EventsPage
			if reply.Error != nil || json.Unmarshal(reply.Result, &page) != nil || page.NextCursor == nil || page.Covered != nil {
				t.Fatalf("bad fragment page %s: %+v", reply.Result, reply.Error)
			}
			r.Cursor = *page.NextCursor
			for _, change := range []func(*EventsRequest){
				func(x *EventsRequest) { x.ToBlock = end.Height },
				func(x *EventsRequest) { x.BlockHash = end.Hash },
				func(x *EventsRequest) {
					x.Cursor = x.Cursor[:32] + "AA" + x.Cursor[34:]
					if x.Cursor == r.Cursor {
						x.Cursor = x.Cursor[:32] + "BB" + x.Cursor[34:]
					}
				},
			} {
				bad := r
				change(&bad)
				got := call(t, h, "invisi_getEvents", []any{bad}, "")
				if got.Error == nil || got.Error.Code != -32102 || s.pages != 1 {
					t.Fatalf("accepted modified cursor or request: %+v", got.Error)
				}
			}
			reply = call(t, h, "invisi_getEvents", []any{r}, "")
			if reply.Error != nil || json.Unmarshal(reply.Result, &page) != nil || page.NextCursor != nil ||
				page.Covered == nil || page.Covered.From != r.FromBlock || page.Covered.Through != end.Height || page.Covered.EndHash != end.Hash {
				t.Fatalf("bad final fragment %s: %+v", reply.Result, reply.Error)
			}
		})
	}
}
