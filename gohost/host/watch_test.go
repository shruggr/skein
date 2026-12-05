package host

import (
	"context"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// plan-facts-index step 5, through the whole host: an instance's app emits a watch fact (the test app
// `next`, its /watch row); the host's stock Watches registers it with the node; when another
// instance's registration brings the watched transaction in, the node's event reaches the app's
// callback row through delivery, logged in the node's order. A restart sends nothing again.

// appRecord: an instance record for h as the maker writes it (the app `next`), so the host's start
// reads h's watch facts (the test records of app() are not instance records the maker can read).
func (v *env) appRecord(h string) {
	v.t.Helper()
	c := rawCID([]byte(h))
	rec := dagcbor.MustEncode(map[string]any{"entry": c, "genesis": c, "tree": c, "own_chain": false, "apps": []any{"next"}})
	if err := v.h.Store().PutRecords(store.KV{Key: store.InstanceKey(h), Value: rec}); err != nil {
		v.t.Fatal(err)
	}
}

// nodeFacts: the node's facts under name.
func (v *env) nodeFacts(name string) []any {
	v.t.Helper()
	var out []any
	if err := v.h.Pool().View(context.Background(), "chain", func(c *pool.Call) error {
		out = okv(v.t)(c.Op("events", map[string]any{"name": name})).([]any)
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

func waitUntil(t testing.TB, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWatchDelivered(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", false)
		v.appRecord("app")
		v.app("ov", true)
		f := v.chain.Fund(1)
		v.headers(v.chain.Mine(f))
		t1 := v.chain.Spend(f, 0, 900, nil)
		watched := "tx/" + t1.TxID().String()
		if r := v.post("/@app/watch", []byte(watched+"/svc")); r.status != 200 {
			t.Fatalf("watch: %s", r)
		}
		fact := "chain/watcher/" + watched + "/app/next/svc"
		waitUntil(t, "the watcher fact at the node", func() bool { return len(v.nodeFacts(fact)) == 1 })
		if n := len(v.nodeEvents("chain/watch/app/next/svc")); n != 0 {
			t.Fatalf("told before t1 is held: %d", n)
		}
		if r := v.post("/@ov/submit", chaintest.BEEF(t, t1)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		v.exactly("app", "next/svc", 10*time.Second)
		if n := len(v.nodeEvents("chain/watch/app/next/svc")); n != 1 {
			t.Fatalf("the node's events to the app: %d", n)
		}
		ev := v.nodeFacts("chain/watch/app/next/svc")[0].(map[string]any)["record"].(map[string]any)
		ch := ev["changes"].([]any)[0].(map[string]any)
		if ch["name"] != watched || ch["status"] != "pending" {
			t.Fatalf("the change: %v", ch)
		}

		// A restart: the start's whole read finds the fact registered; nothing sent again.
		before := len(v.nodeFacts(fact))
		v.stop()
		v.start()
		time.Sleep(500 * time.Millisecond)
		if n := len(v.nodeFacts(fact)); n != before {
			t.Fatalf("the watcher fact again after a restart: %d → %d", before, n)
		}
		if n := len(v.nodeEvents("chain/watch/app/next/svc")); n != 1 {
			t.Fatalf("the app told again after a restart: %d", n)
		}
	})
}
