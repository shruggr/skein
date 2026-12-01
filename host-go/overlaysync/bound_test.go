package overlaysync

// build-syncfix, Go-native (the same cases are Node-recorded scenarios in flows.json): item 1 — the
// odd block's held last transaction proven and the pull going on; item 2 — a peer's claimed tip of
// 2^53-1 or 4294967295 plans no range above our own header tip, the ranges counted.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/cbor"
)

type boundWorld struct {
	mu       sync.Mutex
	blocks   map[int][]string
	ourTip   int
	held     map[string]bool
	locator  map[string]any
	next     func(from int64) any
	lines    []string
	admitted []string
	headers  int
	proofs   []string
	fetched  []string
}

func newBoundWorld(locator map[string]any) *boundWorld {
	w := &boundWorld{blocks: map[int][]string{}, ourTip: 13, held: map[string]bool{}, locator: locator}
	for h := 2; h <= 13; h++ {
		n := 2
		if h == 5 {
			n = 3
		}
		for i := 0; i < n; i++ {
			w.blocks[h] = append(w.blocks[h], displayHex(sha256d([]byte(fmt.Sprintf("t %d.%d", h, i)))))
		}
	}
	return w
}

func (w *boundWorld) root(h int) string {
	lv := cutTree(w.blocks[h])
	return displayHex(lv[len(lv)-1][0])
}

func (w *boundWorld) bump(t *testing.T, h int) string {
	var leaves []mpLeaf
	for i, x := range w.blocks[h] {
		leaves = append(leaves, mpLeaf{Offset: uint64(i), Hash: x, Txid: true})
	}
	mp, err := newMerklePath(uint64(h), [][]mpLeaf{leaves})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", mp.toBinary())
}

func (w *boundWorld) run(t *testing.T, rangeHeights int) {
	t.Helper()
	s := New(Options{
		OverlayOf: func(string, string) (string, bool) { return "overlay", true },
		Local: func(_ context.Context, _, _, fn string, _ url.Values) ([]byte, error) {
			switch fn {
			case "anchors":
				return []byte(`{"topic":"tm_t","anchors":[]}`), nil
			case "admitted":
				return []byte(`{"topic":"tm_t","blocks":[],"nextHeight":null}`), nil
			}
			return []byte(`{}`), nil
		},
		OwnBeat: func(string, string) ([]byte, bool) { return nil, false },
		Submit: func(_, _ string, beef []byte) (string, string, string) {
			w.mu.Lock()
			w.fetched = append(w.fetched, string(beef))
			w.mu.Unlock()
			return "accept", "", ""
		},
		Proof: func(_, txid string, path []byte) error {
			mp, err := bumpFromBinary(path)
			if err != nil {
				return err
			}
			root, err := mp.computeRoot(txid, true)
			ok := err == nil && root == w.root(int(mp.BlockHeight))
			w.mu.Lock()
			w.proofs = append(w.proofs, fmt.Sprintf("%s@%d %v", txid[:8], mp.BlockHeight, ok))
			w.mu.Unlock()
			return nil
		},
		Request: func(_ context.Context, _, _, _, topic string, frame []byte) ([]byte, error) {
			v, err := cbor.Decode(frame)
			if err != nil {
				return nil, err
			}
			switch prop(v, "kind") {
			case "locator":
				a := map[string]any{"kind": "locator", "topic": topic}
				for k, x := range w.locator {
					a[k] = x
				}
				return cbor.Encode(a)
			case "admitted":
				from, to := prop(v, "fromHeight").(int64), prop(v, "toHeight").(int64)
				w.mu.Lock()
				w.admitted = append(w.admitted, fmt.Sprintf("%d..%d", from, to))
				w.mu.Unlock()
				var blocks []any
				for h := from; h <= min(to, 13); h++ {
					blocks = append(blocks, map[string]any{"height": h, "blockHash": displayHex(sha256d([]byte(fmt.Sprintf("header %d", h)))), "txids": anyOf(w.blocks[int(h)]), "bump": w.bump(t, int(h))})
				}
				var next any
				if w.next != nil {
					next = w.next(from)
				}
				return cbor.Encode(map[string]any{"kind": "admitted", "topic": topic, "blocks": blocks, "nextHeight": next})
			case "tx":
				return cbor.Encode(map[string]any{"kind": "tx", "txid": prop(v, "txid"), "beef": []byte(prop(v, "txid").(string))})
			case "tail":
				return cbor.Encode(map[string]any{"kind": "tail", "topic": topic, "txids": []any{}})
			}
			return cbor.Encode(map[string]any{"kind": "error", "message": "no such request"})
		},
		Beats:        func(string, string) []Beat { return nil },
		Self:         func(string) string { return "me" },
		RangeHeights: rangeHeights,
		Log: func(_, line string) {
			w.mu.Lock()
			w.lines = append(w.lines, line)
			w.mu.Unlock()
		},
	})
	s.header = func(_ string, height any) (*Header, error) {
		f, _ := jsNumber(height)
		w.mu.Lock()
		w.headers++
		w.mu.Unlock()
		h := int(f)
		if float64(h) != f || h < 2 || h > w.ourTip || w.blocks[h] == nil {
			return nil, nil
		}
		return &Header{Hash: displayHex(sha256d([]byte(fmt.Sprintf("header %d", h)))), Root: w.root(h)}, nil
	}
	s.holdsTx = func(_ string, txid any) (bool, error) { t, _ := txid.(string); return w.held[t], nil }
	s.Reconnect("h", "overlay", "tm_t", "P")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := s.Idle(ctx); err != nil {
		t.Fatal(err)
	}
	sort.Strings(w.admitted)
}

func anyOf(ts []string) []any {
	out := make([]any, len(ts))
	for i, x := range ts {
		out[i] = x
	}
	return out
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		x, _ := json.Marshal(want)
		t.Fatalf("%s:\n got  %s\n want %s", what, g, x)
	}
}

func TestOddBlockLastHeldProvenPullGoesOn(t *testing.T) {
	w := newBoundWorld(map[string]any{"genesisHeight": int64(5), "tipHeight": int64(6)})
	w.held[w.blocks[5][1]], w.held[w.blocks[5][2]], w.held[w.blocks[6][0]] = true, true, true
	w.run(t, 0)
	eq(t, "proofs", w.proofs, []string{w.blocks[5][1][:8] + "@5 true", w.blocks[5][2][:8] + "@5 true", w.blocks[6][0][:8] + "@6 true"})
	eq(t, "fetched", w.fetched, []string{w.blocks[5][0], w.blocks[6][1]})
	eq(t, "lines", w.lines, []string{"sync: tm_t: agreed with P through 4; pulling 5..6 from 1 peer(s)"})
}

func TestClaimedTip2pow53IsABadAnswer(t *testing.T) {
	// 2^53-1: a bad answer, nothing read or asked.
	w := newBoundWorld(map[string]any{"genesisHeight": int64(2), "tipHeight": int64(1<<53 - 1)})
	w.run(t, 0)
	eq(t, "ranges", len(w.admitted), 0)
	eq(t, "header reads", w.headers, 0)
	eq(t, "lines", w.lines, []string{"sync: tm_t from P: P: locator: tipHeight 9007199254740991 is not a height"})
}

func TestClaimedTipU32BoundedByOurHeaders(t *testing.T) {
	// 4294967295: bounded by our tip, 13.
	w := newBoundWorld(map[string]any{"genesisHeight": int64(2), "tipHeight": int64(4294967295)})
	w.run(t, 0)
	eq(t, "ranges", w.admitted, []string{"2..13"})
	if w.headers > 1+32+24 {
		t.Fatalf("header reads %d", w.headers)
	}
	eq(t, "lines", w.lines, []string{
		"sync: tm_t: agreed with P through 1; pulling 2..13 from 1 peer(s)",
		"sync: tm_t: no header of ours above 13 yet: P's 14..4294967295 left for its next changed beat",
	})
	w = newBoundWorld(map[string]any{"genesisHeight": int64(2), "tipHeight": int64(4294967295)})
	w.run(t, 3)
	eq(t, "ranges of 3", w.admitted, []string{"11..13", "2..4", "5..7", "8..10"})
	t.Logf("claimed tip 4294967295: %d ranges planned (rangeHeights 3), %d header reads", len(w.admitted), w.headers)

	w = newBoundWorld(map[string]any{"genesisHeight": int64(20), "tipHeight": int64(4294967295)})
	w.run(t, 0)
	eq(t, "ranges", len(w.admitted), 0)
	eq(t, "lines", w.lines, []string{"sync: tm_t: no header of ours at 20 yet: P's 20..4294967295 left for its next changed beat"})

	for _, c := range []struct {
		locator map[string]any
		line    string
	}{
		{map[string]any{"genesisHeight": int64(2), "tipHeight": int64(1 << 32)}, "tipHeight 4294967296 is not a height"},
		{map[string]any{"genesisHeight": int64(2), "tipHeight": 1e300}, "tipHeight 1e+300 is not a height"},
		{map[string]any{"genesisHeight": 2.5, "tipHeight": int64(13)}, "genesisHeight 2.5 is not a height"},
		{map[string]any{"genesisHeight": int64(-1), "tipHeight": int64(13)}, "genesisHeight -1 is not a height"},
		{map[string]any{"genesisHeight": int64(2), "tipHeight": int64(13), "agreedHeight": 0.5}, "agreedHeight 0.5 is not a height"},
		{map[string]any{"genesisHeight": int64(2), "tipHeight": int64(13), "agreedHeight": int64(14)}, "agreedHeight 14 is above tipHeight 13"},
	} {
		w = newBoundWorld(c.locator)
		w.run(t, 0)
		eq(t, "lines", w.lines, []string{"sync: tm_t from P: P: locator: " + c.line})
		eq(t, "ranges", len(w.admitted), 0)
	}
}

func TestNextHeightNotAHeight(t *testing.T) {
	w := newBoundWorld(map[string]any{"genesisHeight": int64(2), "tipHeight": int64(13)})
	w.next = func(from int64) any { return float64(from) + 1e-9 }
	w.run(t, 0)
	eq(t, "ranges", w.admitted, []string{"2..13"})
	eq(t, "lines", w.lines, []string{
		"sync: tm_t: agreed with P through 1; pulling 2..13 from 1 peer(s)",
		"sync: tm_t: 2..13 from P: nextHeight 2.000000001 is not a height",
	})
}
