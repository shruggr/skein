package deliver

import (
	"context"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

// One registration → one node event → one delivery: the watcher's entry logs it under its callback
// row, at the node's place, with the record's blocks; the marker is that place; Wait says Delivered.
func TestDeliver(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		tx := v.spends(1)[0]
		evs := v.register("ov", "/submit", tx)
		if len(evs) != 1 {
			t.Fatalf("events %+v", evs)
		}
		v.wait(evs, Delivered)
		got := v.exactly("ov", "next/svc")
		if len(got) != 1 || order(got[0], *evs[0].Place) != 0 {
			t.Fatalf("%v", got)
		}
		// The entry: its door names the callback row and carries the record's blocks, now the
		// watcher's own.
		rec, _ := dagcbor.Map(evs[0].Message)
		var door map[string]any
		if err := v.p.View(context.Background(), "ov", func(c *pool.Call) error {
			tip := okv(t)(c.Op("tip", nil)).(cid.Cid)
			door = okv(t)(c.Op("get", tip)).(map[string]any)["door"].(map[string]any)
			for _, b := range rec["blocks"].([]any) {
				if okv(t)(c.Op("has", b)) != true {
					t.Fatalf("block %v not the watcher's", b)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if bs, _ := door["blocks"].([]any); len(bs) != len(rec["blocks"].([]any)) {
			t.Fatalf("door %v", door)
		}
		if !v.settledAll(5 * time.Second) {
			t.Fatal("a loop still runs")
		}
	})
}

// The arrival from an `events` row (no kernel): the record as given, its callback as the name, the
// place, the blocks, the service flag, the stamp.
func TestArrival(t *testing.T) {
	th := rawCID([]byte("thread"))
	b := rawCID([]byte("tx"))
	rec := map[string]any{"kind": "event", "app": "chain", "event": "chain/watch/w&x+y%=#/next/svc", "watcher": "w&x+y%=#",
		"callback": "next/svc", "blocks": []any{b}}
	r := row{place: chain.Place{S: 7, I: 2, Thread: th}, record: rec}
	now := time.Unix(1764547200, 5)
	got := dagcbor.MustEncode(arrivalOf(r, "next/svc", []any{map[string]any{"cid": b, "bytes": []byte("tx")}}, now))
	want := dagcbor.MustEncode(map[string]any{
		"event": rec, "name": "next/svc", "service": "chain", "time": []any{int64(1764547200), int64(5)},
		"place":  map[string]any{"s": int64(7), "i": int64(2), "thread": th},
		"blocks": []any{map[string]any{"cid": b, "bytes": []byte("tx")}},
	})
	if string(got) != string(want) {
		t.Fatal("the arrival differs")
	}
	if h, cb, ok := splitAddress("chain/watch/w&x+y%=#/next/svc"); !ok || h != "w&x+y%=#" || cb != "next/svc" {
		t.Fatalf("%q %q %v", h, cb, ok)
	}
	for _, bad := range []string{"broadcast", "chain/watch/", "chain/watch/h", "chain/watch//x", "chain/watch/h/"} {
		if _, _, ok := splitAddress(bad); ok {
			t.Fatalf("%q split", bad)
		}
	}
}

// What a refusal means (no kernel): ERR_DELIVERED → Delivered; ERR_HALTED → a stop; anything else →
// Refused with the refusal (404 and ERR_SERVICE logged as wiring).
func TestClassify(t *testing.T) {
	d := &Deliverer{log: quiet}
	w := &watcher{addr: "chain/watch/h/x"}
	r := row{place: chain.Place{S: 1}}
	ref := func(status int64, code string) dagcbor.Raw {
		return dagcbor.MustEncode(map[string]any{"status": status, "code": code, "reason": "why"})
	}
	if res, err := d.refused(w, r, ref(409, "ERR_DELIVERED")); err != nil || res.Outcome != Delivered {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := d.refused(w, r, ref(503, "ERR_HALTED")); err == nil {
		t.Fatal("halted did not stop")
	} else if _, ok := isStop(err); !ok {
		t.Fatal(err)
	}
	for _, c := range []struct {
		s    int64
		code string
	}{{418, "ERR_NO"}, {409, "ERR_SPENT"}, {500, "ERR_CHECK"}, {404, "ERR_NOT_FOUND"}, {403, "ERR_SERVICE"}} {
		res, err := d.refused(w, r, ref(c.s, c.code))
		if err != nil || res.Outcome != Refused || res.Status != c.s || res.Code != c.code || res.Reason != "why" {
			t.Fatalf("%d %s: %+v %v", c.s, c.code, res, err)
		}
	}
}
