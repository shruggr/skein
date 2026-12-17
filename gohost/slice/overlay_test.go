package slice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/arctest"
)

// The overlay (skein-overlay, SKEIN_OVERLAY_DIR) on the whole host, its chain app installed first, the
// broadcaster a stand-in Arcade: the chain's news reaches the overlay through its chain app's follow
// fact chain/tx/<txid>, which the overlay's class `status` hears. A proof adds the transaction to its
// block's fact overlay/block/<topic>/<merkle root>; a rejection rolls it back (its admit fact and its
// previous coin's spent fact to the zero hash, the coin given back to ls_demo); the lookup answer's
// BEEF is the instance's chain/tx as it stands, before and after the proof.

// submitOv: POST tx's BEEF to /@<h>/overlay/submit naming tm_demo: the STEAK.
func (e *env) submitOv(h string, tx *transaction.Transaction) steak {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), "POST", e.base+"/@"+h+"/overlay/submit", bytes.NewReader(e.beef(tx)))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Topics", "tm_demo")
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		e.t.Fatal(err)
	}
	var s steak
	if resp.StatusCode != 200 || json.Unmarshal(buf.Bytes(), &s) != nil {
		e.t.Fatalf("submit %s: %d %s", hexID(tx), resp.StatusCode, buf.Bytes())
	}
	return s
}

// latestOf: the newest version of the fact name in h (ok false: never stated).
func (e *env) latestOf(h, name string) (store.FactAt, bool) {
	e.t.Helper()
	var f store.FactAt
	var ok bool
	e.view(h, func(s store.View) {
		var err error
		if f, ok, err = store.Latest(s, name); err != nil {
			e.t.Fatal(err)
		}
	})
	return f, ok
}

// waitProof: h's chain app has stated tx's proof (chain/proof/<txid> a BUMP record): the chain-status
// service's message for a transaction proven when it was recorded comes after the submit.
func (e *env) waitProof(h string, tx *transaction.Transaction) {
	e.t.Helper()
	eventually(e.t, time.Minute, h+": chain/proof of "+hexID(tx), func() bool {
		f, ok := e.latestOf(h, "chain/proof/"+hexID(tx))
		return ok && !chain.IsZero(f.Record)
	})
}

// demoState: ls_demo's word on an output of tm_demo (its fact overlay/demo/tm_demo/<txid>.<v10>).
func (e *env) demoState(h string, tx *transaction.Transaction, vout uint32) any {
	e.t.Helper()
	rs := e.events(h, fmt.Sprintf("overlay/demo/tm_demo/%s.%010d", hexID(tx), vout))
	if len(rs) == 0 {
		return nil
	}
	return rs[len(rs)-1].record["state"]
}

// lookupBump: the lookup answer for tm_demo's outputs: whether the BEEF given with tx's output
// carries tx's merkle path.
func (e *env) lookupBump(h string, tx *transaction.Transaction) bool {
	e.t.Helper()
	r, err := e.do(context.Background(), "POST", "/@"+h+"/overlay/lookup", "application/json", []byte(`{"service":"ls_demo","query":{"topic":"tm_demo"}}`))
	if err != nil || r.status != 200 {
		e.t.Fatalf("lookup: %s %v", r, err)
	}
	var ans struct {
		Type    string
		Outputs []struct {
			Beef        []int
			OutputIndex int
		}
	}
	if err := json.Unmarshal(r.body, &ans); err != nil || ans.Type != "output-list" {
		e.t.Fatalf("lookup: %s %v", r, err)
	}
	for _, o := range ans.Outputs {
		b := make([]byte, len(o.Beef))
		for i, x := range o.Beef {
			b[i] = byte(x)
		}
		bf, err := transaction.NewBeefFromBytes(b)
		if err != nil {
			e.t.Fatal(err)
		}
		if bf.FindTransaction(hexID(tx)) != nil {
			return bf.FindBump(hexID(tx)) != nil
		}
	}
	e.t.Fatalf("lookup: no output of %s", hexID(tx))
	return false
}

func TestOverlayChainNews(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{})
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ov")
		f := e.fund(4)
		lock := e.c.DemoLock()

		// A proof: one version of the block fact {count 1, xor, txid}; the lookup's BEEF follows.
		tk := e.c.Spend(f, 0, 1, lock)
		if s := e.submitOv("ov", tk); len(s["tm_demo"].OutputsToAdmit) != 1 {
			t.Fatalf("the STEAK: %v", s)
		}
		eventually(t, time.Minute, "tk posted", func() bool { return len(postsOf(a, tk)) > 0 })
		e.waitProof("ov", f) // the lookup's BEEF: tk with its proven parent f
		if e.lookupBump("ov", tk) {
			t.Fatal("the lookup's BEEF carries a proof before the proof")
		}
		e.headers(e.mine(tk))
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), e.c.Height(), "")
		e.waitProven(tk, 0)
		root, err := tk.MerklePath.ComputeRoot(tk.TxID())
		if err != nil {
			t.Fatal(err)
		}
		blockName := "overlay/block/tm_demo/" + root.String()
		eventually(t, time.Minute, "the block fact", func() bool { return len(e.events("ov", blockName)) == 1 })
		v := e.events("ov", blockName)[0].record
		if v["count"] != int64(1) && v["count"] != uint64(1) {
			t.Fatalf("the block fact: %v", v)
		}
		if x, _ := v["txid"].([]byte); !bytes.Equal(x, tk.TxID()[:]) {
			t.Fatalf("the block fact's txid: %v", v)
		}
		if x, _ := v["xor"].([]byte); !bytes.Equal(x, tk.TxID()[:]) {
			t.Fatalf("the block fact's xor: %v", v)
		}
		if !e.lookupBump("ov", tk) {
			t.Fatal("the lookup's BEEF carries no proof after the proof")
		}

		// A rejection: p admitted; x spends p:0 and is admitted; the broadcaster rejects x: x rolled
		// back, p:0 given back.
		p := e.c.Spend(f, 1, 2, lock)
		e.submitOv("ov", p)
		x := e.c.Spend(p, 0, 1, lock)
		a.Answer(hexID(x), arctest.Invalid)
		if s := e.submitOv("ov", x); len(s["tm_demo"].CoinsToRetain) != 1 {
			t.Fatalf("x's STEAK: %v", s)
		}
		admitX := "overlay/admit/tm_demo/" + hexID(x)
		spentP := "overlay/spent/tm_demo/" + hexID(p) + ".0"
		eventually(t, time.Minute, "the rejection stated", func() bool { return e.rejection(x) != nil })
		eventually(t, time.Minute, "x rolled back", func() bool {
			f, ok := e.latestOf("ov", admitX)
			return ok && chain.IsZero(f.Record)
		})
		if f, ok := e.latestOf("ov", spentP); !ok || !chain.IsZero(f.Record) {
			t.Fatalf("p:0's spent fact after the rollback: %v %v", f, ok)
		}
		if f, ok := e.latestOf("ov", "overlay/admit/tm_demo/"+hexID(p)); !ok || chain.IsZero(f.Record) {
			t.Fatalf("p's admit fact: %v %v", f, ok)
		}
		if s := e.demoState("ov", x, 0); s != "reverted" {
			t.Fatalf("ls_demo on x:0: %v", s)
		}
		if s := e.demoState("ov", p, 0); s != "admitted" {
			t.Fatalf("ls_demo on p:0 (given back): %v", s)
		}
	})
}
