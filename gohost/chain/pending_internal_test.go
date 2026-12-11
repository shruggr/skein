package chain

import (
	"bytes"
	"fmt"
	"sort"
	"testing"

	"github.com/shruggr/skein/gohost/store"
)

// fixedView: a chain view over fixed keys and blocks (the overlay's committed side).
type fixedView struct {
	store.View
	keys   []store.KV
	blocks map[string][]byte
}

func (v *fixedView) Get(c []byte) ([]byte, bool, error) { b, ok := v.blocks[string(c)]; return b, ok, nil }
func (v *fixedView) Has(c []byte) (bool, error)        { _, ok := v.blocks[string(c)]; return ok, nil }
func (v *fixedView) Key(k []byte) ([]byte, bool, error) {
	for _, kv := range v.keys {
		if bytes.Equal(kv.Key, k) {
			return kv.Value, true, nil
		}
	}
	return nil, false, nil
}
func (v *fixedView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	var out []store.KV
	for _, kv := range v.keys {
		if bytes.Compare(kv.Key, lo) >= 0 && (hi == nil || bytes.Compare(kv.Key, hi) < 0) {
			out = append(out, kv)
		}
	}
	sort.Slice(out, func(i, j int) bool { c := bytes.Compare(out[i].Key, out[j].Key); return (c < 0) != reverse })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func keysText(rows []store.KV) string {
	var b bytes.Buffer
	for _, r := range rows {
		fmt.Fprintf(&b, "%s=%s ", r.Key, r.Value)
	}
	return b.String()
}

// The pending read (A-11): the committed keys with the frame's pending half on top — a pending put in
// place of the committed value of its key, a pending delete hiding it, new keys in their order; reverse
// and limit kept; a pending block found before the committed ones.
func TestPendingView(t *testing.T) {
	v := &fixedView{
		keys:   []store.KV{{Key: []byte("a1"), Value: []byte("c")}, {Key: []byte("a2"), Value: []byte("c")}, {Key: []byte("a4"), Value: []byte("c")}, {Key: []byte("b1"), Value: []byte("c")}},
		blocks: map[string][]byte{"x": []byte("old")},
	}
	o := over(v, &store.ChainPart{
		Puts:   []store.KV{{Key: []byte("a2"), Value: []byte("p")}, {Key: []byte("a3"), Value: []byte("p")}, {Key: []byte("a5"), Value: []byte("p")}},
		Dels:   [][]byte{[]byte("a4")},
		Blocks: []store.KV{{Key: []byte("y"), Value: []byte("new")}},
	})
	for _, c := range []struct {
		limit   int
		reverse bool
		want    string
	}{
		{0, false, "a1=c a2=p a3=p a5=p "},
		{0, true, "a5=p a3=p a2=p a1=c "},
		{1, true, "a5=p "},
		{2, false, "a1=c a2=p "},
	} {
		rows, err := o.Keys([]byte("a"), []byte("b"), c.limit, c.reverse)
		if err != nil {
			t.Fatal(err)
		}
		if got := keysText(rows); got != c.want {
			t.Fatalf("limit %d reverse %v: %q, want %q", c.limit, c.reverse, got, c.want)
		}
	}
	if x, ok, _ := o.Key([]byte("a4")); ok {
		t.Fatalf("a deleted key: %s", x)
	}
	if x, ok, _ := o.Key([]byte("a2")); !ok || string(x) != "p" {
		t.Fatalf("a put key: %s", x)
	}
	if x, ok, _ := o.Get([]byte("y")); !ok || string(x) != "new" {
		t.Fatal("a pending block")
	}
	if x, ok, _ := o.Get([]byte("x")); !ok || string(x) != "old" {
		t.Fatal("a committed block")
	}
}
