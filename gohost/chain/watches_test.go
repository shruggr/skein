package chain

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

// plan-facts-index step 5: a watch from app code. The test app `next` emits next/watching/<body> from
// its /watch row; Watches registers it with the node; the node decides who is told.

// commitTo: CHECK and COMMIT of a request to instance h on its queue (its handler runs); the COMMIT's
// committed answer.
func (v *env) commitTo(h, path string, body []byte) map[string]any {
	v.t.Helper()
	var out map[string]any
	err := v.p.Job(context.Background(), h, func(w *pool.Writer) error {
		r, err := w.Check(request(path, body))
		if err != nil {
			return err
		}
		fs, err := dagcbor.Fields(r.OK)
		if err != nil || fs["ready"] == nil {
			v.t.Fatalf("%s %s: not ready: %v %q", h, path, refusal(v.t, r), r.Error)
		}
		c, err := w.Commit(fs["ready"])
		if err != nil {
			return err
		}
		out = committed(c)
		return nil
	})
	if err != nil {
		v.t.Fatal(err)
	}
	if out == nil {
		v.t.Fatalf("%s %s: not committed", h, path)
	}
	return out
}

// watches: a Watches over the env's chain service for the test instances (each the app `next`),
// wired into the sink; not started.
type sent struct {
	mu  sync.Mutex
	got []string // "<watched> <code>"
}

func (s *sent) add(w Watch, code string, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, w.Watched+" "+code)
}

func (s *sent) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...)
}

func (v *env) watches(wire bool, handles ...string) (*Watches, *sent) {
	v.t.Helper()
	ins := make([]WatchInstance, len(handles))
	for i, h := range handles {
		ins[i] = WatchInstance{Handle: h, Apps: []string{"next"}}
	}
	wt, err := NewWatches(v.svc, WatchesConfig{Instances: func() ([]WatchInstance, error) { return ins, nil }, Log: quiet})
	if err != nil {
		v.t.Fatal(err)
	}
	s := &sent{}
	wt.onSent = s.add
	if wire {
		v.sinkHook = wt.Notices
	}
	v.t.Cleanup(wt.Close)
	return wt, s
}

// passNow: one whole read and pass of wt, on the caller's goroutine (no loop).
func passNow(t testing.TB, wt *Watches) {
	t.Helper()
	wt.mu.Lock()
	wt.all = true
	wt.mu.Unlock()
	if !wt.pass() {
		t.Fatal("the pass left something to try again")
	}
}

func waitFor(t testing.TB, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func txWatched(tx *transaction.Transaction) string { return "tx/" + tx.TxID().String() }

// watchRecords: the node's events addressed chain/watch/<h>/next/svc seen by the sink, decoded.
func (v *env) watchRecords(h string) []map[string]any {
	var out []map[string]any
	for _, e := range v.sink.emits(v.t, WatchAddress(h, "next/svc")) {
		m, err := dagcbor.Map(e.Message)
		if err != nil {
			v.t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func changesOf(rec map[string]any) []map[string]any {
	var out []map[string]any
	for _, x := range rec["changes"].([]any) {
		out = append(out, x.(map[string]any))
	}
	return out
}

func TestWatchArrival(t *testing.T) {
	now := time.Unix(1764547200, 5)
	x := Watch{Handle: "w&x+y%=#", Watched: "tx/" + string(bytes.Repeat([]byte("a"), 64)), Callback: "next/svc"}
	got := dagcbor.MustEncode(watchArrival(x, now))
	want := dagcbor.MustEncode(map[string]any{
		"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": "/chain/watch",
			"query": "?watcher=w%26x%2By%25%3D%23&callback=next%2Fsvc", "headers": map[string]any{},
			"body": dagcbor.MustEncode(map[string]any{"name": x.Watched})}},
		"time": []any{int64(1764547200), int64(5)}, "service": "chain"})
	if !bytes.Equal(got, want) {
		t.Fatalf("%x\n%x", got, want)
	}
	if n := x.Name(); n != "chain/watcher/"+x.Watched+"/w&x+y%=#/next/svc" {
		t.Fatal(n)
	}
	for _, c := range []struct{ name, watched, callback string }{
		{"next/watching/tx/ab/svc", "tx/ab", "next/svc"},
		{"overlay/watching/output/ab.0/chain", "output/ab.0", "overlay/chain"},
		{"next/watching/tx/ab/a/b/c", "tx/ab", "next/a/b/c"},
		{"next/watching/block/ab/svc", "block/ab", "next/svc"}, // not judged here: the node refuses it
	} {
		w, cb, ok := ParseWatching(c.name)
		if !ok || w != c.watched || cb != c.callback {
			t.Fatalf("%s: %q %q %v", c.name, w, cb, ok)
		}
	}
	for _, n := range []string{"next/watching/tx/ab", "next/watch/tx/ab/svc", "next/watching//ab/svc", "next/watching/tx/ab/svc/", "chain/watch/ov/next/svc", "next/ping"} {
		if _, _, ok := ParseWatching(n); ok {
			t.Fatalf("%s parsed", n)
		}
	}
}

// An app's watch on a transaction not held, on a held one, and on an output: each registered with the
// node from the app's fact; the node tells the watcher when the watched fact exists or changes.
func TestWatchFromApp(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("app")
		v.instance("ov")
		wt, s := v.watches(true, "app", "ov")
		if err := wt.Start(); err != nil {
			t.Fatal(err)
		}
		f := v.funded(1)
		t1 := v.chain.spend(f, 0, 900)

		// t1, not held: the watcher fact only.
		v.commitTo("app", "/watch", []byte(txWatched(t1)+"/svc"))
		w1 := "chain/watcher/" + txWatched(t1) + "/app/next/svc"
		waitFor(t, "the watcher fact of t1", func() bool { return len(v.facts(w1)) == 1 })
		if got := v.watchRecords("app"); len(got) != 0 {
			t.Fatalf("told before t1 is held: %v", got)
		}
		// Another instance registers t1's BEEF: the app hears t1 pending (and ov its own event).
		v.one(v.submit(context.Background(), "ov", "/submit", beefOf(t, t1)))
		recs := v.watchRecords("app")
		if len(recs) != 1 {
			t.Fatalf("the app's events: %v", recs)
		}
		ch := changesOf(recs[0])
		if len(ch) != 1 || ch[0]["name"] != txWatched(t1) || ch[0]["txid"] != t1.TxID().String() || ch[0]["status"] != "pending" {
			t.Fatalf("the change: %v", ch)
		}

		// f, held now (mined at 1): ONE event as it stands, from the watch's own commit.
		v.commitTo("app", "/watch", []byte(txWatched(f)+"/svc"))
		waitFor(t, "f told", func() bool { return len(v.watchRecords("app")) == 2 })
		cf := changesOf(v.watchRecords("app")[1])
		if len(cf) != 1 || cf[0]["name"] != txWatched(f) || cf[0]["status"] != "mined" || cf[0]["height"] != int64(1) {
			t.Fatalf("f: %v", cf)
		}

		// t1's output 0, unspent: nothing; a spender registered by ov: spent by it, its tx carried.
		out := "output/" + t1.TxID().String() + ".0"
		v.commitTo("app", "/watch", []byte(out+"/svc"))
		waitFor(t, "the output's watcher fact", func() bool { return len(v.facts("chain/watcher/"+out+"/app/next/svc")) == 1 })
		if n := len(v.watchRecords("app")); n != 2 {
			t.Fatalf("told of an unspent output: %d events", n)
		}
		t2 := v.chain.spend(t1, 0, 800)
		v.one(v.submit(context.Background(), "ov", "/submit", beefOf(t, t2)))
		waitFor(t, "the spend told", func() bool { return len(v.watchRecords("app")) == 3 })
		rec := v.watchRecords("app")[2]
		co := changesOf(rec)
		t2cid := rec["blocks"].([]any)[0].(cid.Cid)
		if len(co) != 1 || co[0]["name"] != out || co[0]["state"] != "spent" || co[0]["spentBy"] != t2.TxID().String() || !co[0]["tx"].(cid.Cid).Equals(t2cid) {
			t.Fatalf("the output's change: %v (blocks %v)", co, rec["blocks"])
		}

		// A malformed watch: the node refuses it (400 ERR_WATCH), nothing written there.
		n0 := v.logLen(node)
		v.commitTo("app", "/watch", []byte("tx/zz/svc"))
		waitFor(t, "the refusal", func() bool {
			for _, x := range s.all() {
				if x == "tx/zz ERR_WATCH" {
					return true
				}
			}
			return false
		})
		if n := v.logLen(node); n != n0 {
			t.Fatalf("the node's log moved on a refused watch: %d → %d", n0, n)
		}
	})
}

// A stop between the app's save and the node's commit: the next start finds the app's fact and the
// node's missing watcher fact, and sends it; a later start sends nothing.
func TestWatchAfterCrash(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("app")
		f := v.funded(1)
		t1 := v.chain.spend(f, 0, 900)
		v.commitTo("app", "/watch", []byte(txWatched(t1)+"/svc")) // nobody follows the fact yet
		name := "chain/watcher/" + txWatched(t1) + "/app/next/svc"
		if len(v.facts(name)) != 0 {
			t.Fatal("registered with no Watches")
		}
		n0 := v.logLen(node)
		wt, s := v.watches(false, "app")
		passNow(t, wt)
		if len(v.facts(name)) != 1 || v.logLen(node) != n0+1 {
			t.Fatalf("after the start: %d facts, node log %d → %d", len(v.facts(name)), n0, v.logLen(node))
		}
		if got := s.all(); len(got) != 1 || got[0] != txWatched(t1)+" " {
			t.Fatalf("sent %v", got)
		}
		// Another start: the node has it — nothing sent, the node's log unchanged.
		wt2, s2 := v.watches(false, "app")
		passNow(t, wt2)
		if len(s2.all()) != 0 || v.logLen(node) != n0+1 {
			t.Fatalf("a second start sent %v (node log %d)", s2.all(), v.logLen(node))
		}
	})
}
