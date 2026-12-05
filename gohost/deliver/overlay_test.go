package deliver

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// bootOverlay: an overlay instance h from images/default + the overlay app (SKEIN_OVERLAY_DIR), and
// its instance record.
func (v *env) bootOverlay(h, overlayDir string) {
	t := v.t
	t.Helper()
	src, err := v.f.Writer("boot/" + h)
	if err != nil {
		t.Fatal(err)
	}
	img := walk(t, src, filepath.Join(root, "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(t, src, []byte(`{"install": ["../overlay"]}`))})
	args := dagcbor.MustEncode(map[string]any{"image": img, "apps": map[string]any{"../overlay": walk(t, src, overlayDir)},
		"identity": identity, "handle": h, "domain": "localhost", "network": "regtest", "time": []any{1764547200, 0}})
	ans, err := v.p.Boot(context.Background(), h, src, args)
	if err != nil {
		t.Fatal(err)
	}
	if made, _ := dagcbor.Map(ans); made["own_chain"] != false {
		t.Fatalf("the overlay: %v", made)
	}
	if err := v.f.DeleteSet("boot/" + h); err != nil {
		t.Fatal(err)
	}
	if err := v.f.PutRecords(store.KV{Key: store.InstanceKey(h), Value: ans}); err != nil {
		t.Fatal(err)
	}
}

// setUpDemo: the overlay instance h (started) claimed by a test key and its demo topics and lookup
// registered (apptest.SetUpDemo), each a `signed` request CHECKed and COMMITted on h's queue
// (skein-overlay 0.29.0 serves only what root registered).
func (v *env) setUpDemo(h string) {
	t := v.t
	t.Helper()
	ctx := context.Background()
	send := func(path string, hs map[string]string, body []byte, sig dagcbor.Raw) (int, []byte, error) {
		arrival := request(path, body)
		req := arrival["request"].(map[string]any)
		p := req["payload"].(map[string]any)
		hm := map[string]any{}
		for k, x := range hs {
			hm[k] = x
		}
		p["headers"] = hm
		req["signature"] = sig
		var st int
		err := v.p.Job(ctx, h, func(w *pool.Writer) error {
			r, err := w.Check(arrival)
			if err != nil {
				return err
			}
			fs, err := dagcbor.Fields(r.OK)
			if err != nil || fs["ready"] == nil {
				m, _ := dagcbor.Map(r.OK)
				return fmt.Errorf("%s: not ready: %v %q", path, m, r.Error)
			}
			c, err := w.Commit(fs["ready"])
			if err != nil {
				return err
			}
			if committedOf(c) == nil {
				m, _ := dagcbor.Map(c.Reply.OK)
				return fmt.Errorf("%s: not committed: %v", path, m)
			}
			st = 200
			return nil
		})
		return st, nil, err
	}
	if err := apptest.SetUpDemo(ctx, apptest.Root(t), identity, send); err != nil {
		t.Fatal(err)
	}
}

// The real overlay (its demo topic): a tm_demo token submitted through /overlay/submit is registered
// at the node, the node's event is delivered to the overlay's callback row `overlay/chain` (its
// handler `heard` runs the topic), the marker is the event's place, and the answer read
// /overlay/submitted gives the STEAK (not 404 "not heard here yet").
func TestOverlay(t *testing.T) {
	overlayDir := apptest.Overlay(t)
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.bootOverlay("ov", overlayDir)
		v.start()
		v.setUpDemo("ov")
		f := v.funded(1)
		token := v.chain.Spend(f, 0, 1, v.chain.DemoLock())
		beef := chaintest.BEEF(t, token)
		regs := v.submit("ov", "/overlay/submit", beef)
		if len(regs) != 1 || regs[0].Err != nil || len(regs[0].Events) == 0 {
			t.Fatalf("%+v", regs)
		}
		evs := regs[0].Events
		if evs[0].Address != "chain/watch/ov/overlay/chain" {
			t.Fatalf("%s", evs[0].Address)
		}
		v.wait(evs, Delivered)
		got := v.exactly("ov", "overlay/chain")
		if order(got[len(got)-1], *evs[len(evs)-1].Place) != 0 {
			t.Fatalf("%v", got)
		}
		// The answer read, as H8 runs it: the original payload with the answer's path.
		var r kernel.Reply
		if err := v.p.View(context.Background(), "ov", func(c *pool.Call) error {
			var err error
			r, err = c.Check(request("/overlay/submitted", beef))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		m, err := dagcbor.Map(r.OK)
		if err != nil {
			t.Fatalf("%v %q", err, r.Error)
		}
		read, _ := m["read"].(map[string]any)
		ans, _ := read["answer"].(map[string]any)
		if ans == nil {
			t.Fatalf("%v", m)
		}
		body, _ := ans["body"].([]byte)
		if ans["status"] != int64(200) || !bytes.Contains(body, []byte("tm_demo")) || !bytes.Contains(body, []byte("outputsToAdmit")) {
			t.Fatalf("the answer %v %s", ans["status"], body)
		}
		t.Logf("STEAK %s", body)
	})
}
