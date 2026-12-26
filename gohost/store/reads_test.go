package store_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

func block(t *testing.T, w store.Store, v any) cid.Cid {
	t.Helper()
	b := dagcbor.MustEncode(v)
	c, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Put(c.Bytes(), b); err != nil {
		t.Fatal(err)
	}
	return c
}

// The host's reads by name (plan-ka-stage5 commit 1): a thread's newest step (a marker at a place > 0
// is passed over), a fact's latest version, and the latest of every fact under a prefix.
func TestReadsByName(t *testing.T) {
	e := mem.New()
	w, err := e.Writer("x")
	if err != nil {
		t.Fatal(err)
	}
	write := func(s func(w store.Store) store.Step) {
		t.Helper()
		if err := w.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := w.Step(s(w)); err != nil {
			t.Fatal(err)
		}
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	ta := block(t, w, "thread a")
	tb := block(t, w, "thread b")
	k1 := block(t, w, "kernel 1")
	k2 := block(t, w, "kernel 2")
	ans := block(t, w, map[string]any{"status": int64(200), "body": []byte("hi")})
	// tick 1: a's first step, stating host/instance/p.
	write(func(w store.Store) store.Step {
		return store.Step{Thread: ta, At: 1000, Arrival: map[string]any{"request": block(t, w, "request a")}, Kernel: k1, Facts: []store.StepFactOf{{Name: "host/instance/p", ID: block(t, w, "p1")}}}
	})
	// tick 2: b's step, stating a marker of a and host/instance/p and host/instance/q again.
	write(func(w store.Store) store.Step {
		return store.Step{Thread: tb, At: 2000, Fuel: 7, Arrival: map[string]any{"due": nil}, Kernel: k2, Facts: []store.StepFactOf{
			{Name: store.ThreadFacts + ta.String(), ID: tb},
			{Name: "host/instance/p", ID: block(t, w, "p2")},
			{Name: "host/instance/q", ID: block(t, w, "q1")},
		}}
	})
	// tick 3: a ends, its client's answer.
	write(func(w store.Store) store.Step {
		return store.Step{Thread: ta, At: 3000, Fuel: 11, Arrival: map[string]any{"due": nil}, Kernel: k2, Ended: true, Client: ans}
	})
	v, err := e.View("x")
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	st, ok, err := store.ThreadStep(v, ta)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if st.Tick != 3 || !st.Ended || st.Client != ans || st.Thread != ta || !st.Parent.Defined() || st.At != 3000 || st.Fuel != 11 || len(st.Arrival) != 1 {
		t.Fatalf("thread a's newest step: %+v", st)
	}
	if _, ok, _ := store.ThreadStep(v, block(t, w, "none")); ok {
		t.Fatal("a thread with no step has one")
	}
	p, ok, err := store.Latest(v, "host/instance/p")
	if err != nil || !ok || p.Tick != 2 || p.I != 2 {
		t.Fatalf("latest p: %+v %v %v", p, ok, err)
	}
	fs, err := store.LatestUnder(v, "host/instance/")
	if err != nil || len(fs) != 2 || fs[0].Name != "host/instance/p" || fs[0].Tick != 2 || fs[1].Name != "host/instance/q" {
		t.Fatalf("latest under: %+v %v", fs, err)
	}
	all, err := store.Under(v, store.ThreadFacts)
	if err != nil || len(all) != 4 {
		t.Fatalf("under %s: %+v %v", store.ThreadFacts, all, err)
	}
}

// Facts, the kernel's `facts` read over the host's store: one name, a prefix, `after`, `limit`,
// `latest`; the rows in version order across names.
func TestFacts(t *testing.T) {
	e := mem.New()
	w, err := e.Writer("x")
	if err != nil {
		t.Fatal(err)
	}
	th, k := block(t, w, "thread"), block(t, w, "kernel")
	for tick, names := range [][]string{{"a/z", "a/b"}, {"a/b", "b"}, {"a/b/c", "a/z"}} {
		var fs []store.StepFactOf
		for i, n := range names {
			fs = append(fs, store.StepFactOf{Name: n, ID: block(t, w, map[string]any{"tick": int64(tick + 1), "i": int64(i + 1)})})
		}
		if err := w.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := w.Step(store.Step{Thread: th, At: 1, Arrival: map[string]any{"due": nil}, Kernel: k, Facts: fs}); err != nil {
			t.Fatal(err)
		}
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	v, err := e.View("x")
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	thread := store.ThreadFacts + th.String()
	for _, c := range []struct {
		what string
		q    store.FactsQuery
		want string
	}{
		{"one name, no other it starts", store.FactsQuery{Name: "a/b"}, "a/b@1.2 a/b@2.1"},
		{"its first", store.FactsQuery{Name: "a/b", Limit: 1}, "a/b@1.2"},
		{"after", store.FactsQuery{Name: "a/b", HasAfter: true, AfterTick: 1, AfterI: 2}, "a/b@2.1"},
		{"after a version it does not hold", store.FactsQuery{Name: "a/b", HasAfter: true, AfterTick: 1, AfterI: 1}, "a/b@1.2 a/b@2.1"},
		{"latest", store.FactsQuery{Name: "a/b", Latest: true}, "a/b@2.1"},
		{"latest, nothing after", store.FactsQuery{Name: "a/b", Latest: true, HasAfter: true, AfterTick: 2, AfterI: 1}, ""},
		{"no such name", store.FactsQuery{Name: "a"}, ""},
		{"a prefix, by version", store.FactsQuery{Name: "a/", Prefix: true}, "a/z@1.1 a/b@1.2 a/b@2.1 a/b/c@3.1 a/z@3.2"},
		{"a page", store.FactsQuery{Name: "a/", Prefix: true, Limit: 2}, "a/z@1.1 a/b@1.2"},
		{"the next", store.FactsQuery{Name: "a/", Prefix: true, Limit: 2, HasAfter: true, AfterTick: 1, AfterI: 2}, "a/b@2.1 a/b/c@3.1"},
		{"the last", store.FactsQuery{Name: "a/", Prefix: true, Limit: 2, HasAfter: true, AfterTick: 3, AfterI: 1}, "a/z@3.2"},
		{"latest of a prefix", store.FactsQuery{Name: "a/", Prefix: true, Latest: true}, "a/b@2.1 a/b/c@3.1 a/z@3.2"},
		{"latest, limited", store.FactsQuery{Name: "a/", Prefix: true, Latest: true, Limit: 1}, "a/b@2.1"},
		{"every fact", store.FactsQuery{Prefix: true, Limit: 4}, "kernel/step@1.0 " + thread + "@1.0 a/z@1.1 a/b@1.2"},
		// The kernel's paging gap, copied: a page ending between two names of one version.
		{"after a step's version", store.FactsQuery{Prefix: true, Limit: 1, HasAfter: true, AfterTick: 1, AfterI: 0}, "a/z@1.1"},
	} {
		rows, err := store.Facts(v, c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		var got []string
		for _, r := range rows {
			got = append(got, fmt.Sprintf("%s@%d.%d", r.Name, r.Tick, r.I))
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: %s, want %s", c.what, s, c.want)
		}
	}
}
