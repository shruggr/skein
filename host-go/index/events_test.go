package index_test

import (
	"bytes"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/store/storetest"
)

func placeLess(a, b index.Place) bool {
	if a.S != b.S {
		return a.S < b.S
	}
	if a.I != b.I {
		return a.I < b.I
	}
	return bytes.Compare(a.Thread, b.Thread) < 0
}

// The queries (store.zig EventsQuery) against the full list read from the committed home: by name,
// by prefix, after a place, latest per name, limit — each as index.zig eventsRead defines it.
func TestEventsQueries(t *testing.T) {
	h := home{"store/first-cut-1", filepath.Join(storetest.Root(t), "testdata", "store", "first-cut-1")}
	e, err := store.Open("sqlite:" + storeCopy(t, h))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	s, _ := e.Set("ov", true)
	r := index.Open(s)
	all, err := r.Events(index.EventsQuery{Prefix: true})
	if err != nil || len(all) < 20 {
		t.Fatalf("%d events, %v", len(all), err)
	}
	for i := 1; i < len(all); i++ {
		if !placeLess(all[i-1].Place, all[i].Place) {
			t.Fatalf("not in place order at %d", i)
		}
	}
	filter := func(keep func(index.EventRow) bool) []index.EventRow {
		var out []index.EventRow
		for _, x := range all {
			if keep(x) {
				out = append(out, x)
			}
		}
		return out
	}
	q := func(x index.EventsQuery) []index.EventRow {
		got, err := r.Events(x)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	eq := func(what string, got, want []index.EventRow) {
		t.Helper()
		if len(got) == 0 && len(want) == 0 {
			return
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %d rows, want %d", what, len(got), len(want))
		}
	}
	name := all[len(all)/2].Name
	eq("by name", q(index.EventsQuery{Name: name}), filter(func(x index.EventRow) bool { return x.Name == name }))
	eq("a name that is only a prefix", q(index.EventsQuery{Name: "chain/tx"}), nil)
	eq("by prefix", q(index.EventsQuery{Name: "chain/tx/", Prefix: true}), filter(func(x index.EventRow) bool { return strings.HasPrefix(x.Name, "chain/tx/") }))
	at := all[len(all)/3].Place
	eq("after", q(index.EventsQuery{Prefix: true, After: &at}), filter(func(x index.EventRow) bool { return placeLess(at, x.Place) }))
	eq("limit", q(index.EventsQuery{Prefix: true, Limit: 5}), all[:5])
	last := map[string]index.EventRow{}
	for _, x := range all {
		last[x.Name] = x
	}
	eq("latest", q(index.EventsQuery{Name: "chain/", Prefix: true, Latest: true}), filter(func(x index.EventRow) bool {
		return strings.HasPrefix(x.Name, "chain/") && reflect.DeepEqual(last[x.Name], x)
	}))
}
