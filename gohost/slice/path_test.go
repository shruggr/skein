package slice

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
)

// The STEAK of a tm_demo token: admitted by both demo topics.
const tokenSteak = `{"tm_demo":{"outputsToAdmit":[0],"coinsToRetain":[],"coinsRemoved":[]},"tm_chain_demo":{"outputsToAdmit":[0],"coinsToRetain":[],"coinsRemoved":[]}}`

func sameJSON(t testing.TB, got []byte, want string) {
	t.Helper()
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// C1: one submission through every hop, each hop read from where it lives.
func TestPath(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{})
		e.overlays("ov1")
		f := e.fund(4)
		tk := e.token(f, 0)
		beef := e.beef(tk)
		nN, nO := e.tipN(node), e.tipN("ov1")

		// 1. The overlay's check is in front of the node: what it refuses never reaches the node.
		// Bytes that are no BEEF; and the funding alone, which tm_chain_demo cannot judge (its own
		// inputs' sources are not here): unknown is refused, nothing recorded (WP-O4).
		errorOf(t, e.submit("ov1", []byte("not a beef")), 422, "ERR_NOT_ADMITTED")
		if h := errorOf(t, e.submit("ov1", e.beef(f)), 422, "ERR_NOT_ADMITTED"); !strings.HasPrefix(h.Description, "Unknown: tm_chain_demo: MissingParents: ") {
			t.Fatalf("the funding alone: %q", h.Description)
		}
		if e.tipN(node) != nN || e.tipN("ov1") != nO || e.rec.count() != 0 {
			t.Fatal("a submission the gate refused reached the node or the instance")
		}

		// 2. The submission.
		r := e.submit("ov1", beef)
		if r.status != 200 || r.typ != "application/json" {
			t.Fatalf("submit: %s", r)
		}
		sameJSON(t, r.body, tokenSteak)

		// The answer came after the callback's commit: the marker is already set, no wait.
		m := e.delivered("ov1")
		evs := e.nodeEvents("ov1")
		if m == nil || len(evs) != 1 || *m != evs[0].place {
			t.Fatalf("at the answer: marker %v, node events %v", m, evs)
		}

		// The node recorded it: one entry, the register arrival with exactly the client's BEEF.
		nes := e.entriesAfter(node, nN)
		if len(nes) != 1 {
			t.Fatalf("node: %d new entries, want 1", len(nes))
		}
		p := e.payload(node, nes[0])
		body, _ := p["body"].(map[string]any) // the kernel keeps the BEEF as an envelope {form, beef: <its record>}
		bc, _ := body["beef"].(cid.Cid)
		if p["method"] != "POST" || p["path"] != "/chain/register" || p["query"] != "?watcher=ov1&callback=overlay%2Fchain" ||
			body["form"] != "beef" || !bc.Defined() || e.getRec(node, bc) == nil {
			t.Fatalf("node entry: %v", p)
		}
		if !e.has(node, txCID(tk.Bytes())) || !e.has(node, txCID(f.Bytes())) {
			t.Fatal("the node does not hold the BEEF's transactions")
		}
		if st := e.fact(node, "chain/tx/"+hexID(tk)); st == nil || st.record["status"] != "pending" {
			t.Fatalf("node fact chain/tx: %v", st)
		}

		// The node broadcast it, and only it (the funding is proven).
		bs := e.rec.all()
		if len(bs) != 1 || !bytes.Equal(bs[0].Raw, tk.Bytes()) || bs[0].Tx != txCID(tk.Bytes()) {
			t.Fatalf("broadcasts: %v", bs)
		}
		if bt, err := transaction.NewTransactionFromBEEF(bs[0].Beef); err != nil || !sameTx(bt, tk) {
			t.Fatalf("the broadcast's BEEF: %v", err)
		}

		// The event to ov1.
		ev := evs[0].record
		fc, tc := txCID(f.Bytes()), txCID(tk.Bytes())
		if ev["kind"] != "event" || ev["app"] != "chain" || ev["watcher"] != "ov1" || ev["callback"] != callback ||
			ev["event"] != addr("ov1") || !reflect.DeepEqual(ev["blocks"], []any{fc, tc}) {
			t.Fatalf("the event: %v", ev)
		}
		if _, ok := ev["node"]; ok {
			t.Fatalf("the event names a node state (plan-facts-index step 4: none): %v", ev)
		}
		if _, ok := ev["headers"]; ok {
			t.Fatalf("the event names a headers root (plan-facts-index step 4: none): %v", ev)
		}
		ch := ev["changes"].([]any)
		c0, c1 := ch[0].(map[string]any), ch[1].(map[string]any)
		h1 := e.tr.hashAt(1)
		if len(ch) != 2 || c0["txid"] != hexID(f) || c0["status"] != "mined" || c0["height"] != int64(1) || c0["offset"] != int64(1) ||
			c0["block"] != h1.String() || c0["tx"] != fc || c1["txid"] != hexID(tk) || c1["status"] != "pending" || c1["tx"] != tc {
			t.Fatalf("the changes: %v", ch)
		}

		// The instance's callback entry: one, at the event's place, the blocks its own.
		oes := e.entriesAfter("ov1", nO)
		if len(oes) != 1 || oes[0].name() != callback {
			t.Fatalf("ov1: %d new entries", len(oes))
		}
		d := oes[0].door()
		if pl, _ := placeOf(d["place"]); pl != evs[0].place || !reflect.DeepEqual(d["blocks"], []any{fc, tc}) {
			t.Fatalf("the callback's door: %v", d)
		}
		if row, _ := d["row"].(map[string]any); row["name"] != callback || row["service"] != "chain" || row["handler"] != "overlay.overlay.heard" {
			t.Fatalf("the callback's row: %v", d["row"])
		}
		if !e.has("ov1", fc) || !e.has("ov1", tc) {
			t.Fatal("ov1 does not hold the event's blocks")
		}

		// The topic's verdict, a fact of ov1.
		if v, _ := e.verdict("ov1", tk); v != "admitted" {
			t.Fatalf("verdict %q", v)
		}
		vr := e.fact("ov1", "overlay/topic/tx/"+hexID(tk)).record
		tops := vr["topics"].(map[string]any)
		if _, ok := tops["tm_demo"]; !ok {
			t.Fatalf("verdict topics: %v", tops)
		}
		if _, ok := tops["tm_chain_demo"]; !ok {
			t.Fatalf("verdict topics: %v", tops)
		}
		if o := e.fact("ov1", "overlay/topic/output/"+hexID(tk)+".0"); o == nil || o.record["state"] != "admitted" {
			t.Fatalf("output fact: %v", o)
		}

		// The STEAK is the read row's.
		if r2 := e.post("/@ov1/overlay/submitted", beef); r2.status != 200 || !bytes.Equal(r2.body, r.body) {
			t.Fatalf("/overlay/submitted: %s", r2)
		}

		// 3. A repeat: the same STEAK, nothing written anywhere.
		r3 := e.submit("ov1", beef)
		if r3.status != 200 || !bytes.Equal(r3.body, r.body) {
			t.Fatalf("repeat: %s", r3)
		}
		if e.tipN(node) != nN+1 || e.tipN("ov1") != nO+1 || e.rec.count() != 1 || len(e.nodeEvents("ov1")) != 1 {
			t.Fatal("the repeat wrote something")
		}
		e.exactly("ov1")
		e.quiet()
	})
}

// C1's reads, split from TestPath (plan-facts-index step 4, R5): the lookup and /overlay/holds answer
// a BEEF built from the node's chain state record, which the old overlay loads through the `chain`
// import — both gone in step 4. Set aside until the overlay is rebuilt on facts.
func TestPathReads(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{})
		e.overlays("ov1")
		f := e.fund(4)
		tk := e.token(f, 0)
		sameJSON(t, e.submit("ov1", e.beef(tk)).body, tokenSteak)

		// The lookup: a BEEF from the node's current state, verified by go-sdk on the test's headers.
		for _, q := range []map[string]any{{"topic": "tm_demo"}, {"txid": hexID(tk), "outputIndex": 0, "topic": "tm_demo"}} {
			os := lookupOf(t, e.lookupJSON("ov1", q))
			if len(os) != 1 || os[0].OutputIndex != 0 {
				t.Fatalf("lookup %v: %v", q, os)
			}
			sub := e.verifyBEEF(bytesOf(os[0].Beef))
			if !sameTx(sub, tk) || !bytes.Equal(sub.Outputs[0].LockingScript.Bytes(), e.c.DemoLock().Bytes()) {
				t.Fatalf("lookup %v: the subject is not the token", q)
			}
		}
		hr := e.get("/@ov1/overlay/holds?txid=" + hexID(tk))
		var holds struct {
			Via  string `json:"via"`
			Beef string `json:"beef"`
		}
		if hr.status != 200 || json.Unmarshal(hr.body, &holds) != nil || holds.Via == "" || holds.Beef == "" {
			t.Fatalf("/overlay/holds: %s", hr)
		}

	})
}

// refusalOf: the code of a refused node COMMIT ("" when it committed).
func refusalOf(t testing.TB, c pool.Committed) (string, bool) {
	t.Helper()
	if c.Reply.Error != "" {
		t.Fatalf("a frame error: %s", c.Reply.Error)
	}
	v, err := c.Reply.Value()
	if err != nil {
		t.Fatal(err)
	}
	m, _ := v.(map[string]any)
	if r, ok := m["refused"].(map[string]any); ok {
		code, _ := r["code"].(string)
		return code, true
	}
	return "", false
}

// C2: a header alone commits nothing in the instance; a proof before its header is taken at the node and
// reaches the instance only with its header (overlay-facts: the 425 early proof is gone since
// plan-facts-index step 4); then it is placed (/admitted, /totals) and no topic runs again.
func TestMined(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{})
		e.overlays("ov1")
		ctx := context.Background()
		f := e.fund(4)
		tk, other := e.token(f, 0), e.token(f, 1)
		sameJSON(t, e.submit("ov1", e.beef(tk)).body, tokenSteak)
		sameJSON(t, e.submit("ov1", e.beef(other)).body, tokenSteak)
		v0, vp0 := e.verdict("ov1", tk)
		if v0 != "admitted" {
			t.Fatalf("verdict %q", v0)
		}
		sameJSON(t, e.get("/@ov1/overlay/totals?topic=tm_demo").body, `{"topic":"tm_demo","totals":[]}`)
		e.settle("ov1", time.Minute)

		// The header of a block with no topic transaction proven in it: one commit at the node (a
		// `chain/headers` event), none in ov1.
		h2 := e.mine(other) // height 2
		h3 := e.mine(tk)    // height 3
		nN, nO, evN := e.tipN(node), e.tipN("ov1"), len(e.nodeEvents("ov1"))
		tip, cm, err := e.h.Chain().TakeHeaders(ctx, 0, [][]byte{h2})
		if err != nil || !tip.Moved || tip.Height != 2 {
			t.Fatalf("headers: %+v %v", tip, err)
		}
		if _, refused := refusalOf(t, cm); refused {
			t.Fatal("the node refused the header")
		}
		if nes := e.entriesAfter(node, nN); len(nes) != 1 || nes[0].name() != "chain/headers" {
			t.Fatalf("node: %d new entries after the header", len(nes))
		}
		e.settle("ov1", time.Minute)
		if e.tipN("ov1") != nO || len(e.nodeEvents("ov1")) != evN {
			t.Fatal("a header alone reached ov1")
		}
		if v, p := e.verdict("ov1", tk); v != "admitted" || p != vp0 {
			t.Fatalf("a header alone changed the verdict: %q %v", v, p)
		}

		// A proof before its header (plan-facts-index step 4): taken and committed at the node, recorded
		// by its root; ov1 hears nothing yet.
		nN = e.tipN(node)
		c, err := e.h.Chain().OfferProof(ctx, chain.Proof{Txid: hexID(tk), Path: tk.MerklePath.Bytes()})
		if err != nil {
			t.Fatal(err)
		}
		if _, refused := refusalOf(t, c); refused {
			t.Fatalf("the proof was refused: %v", c.Reply)
		}
		if nes := e.entriesAfter(node, nN); len(nes) != 1 || nes[0].name() != "chain/proof" {
			t.Fatalf("node: %d new entries after the proof", len(nes))
		}
		e.settle("ov1", time.Minute)
		if e.tipN("ov1") != nO || len(e.nodeEvents("ov1")) != evN {
			t.Fatal("a proof before its header reached ov1")
		}

		// Its header: the node mines tk in the header step; ov1 hears `mined` once; placed; no topic
		// runs again.
		nN = e.tipN(node)
		tip, cm, err = e.h.Chain().TakeHeaders(ctx, 0, [][]byte{h3})
		if err != nil || !tip.Moved || tip.Height != 3 {
			t.Fatalf("headers: %+v %v", tip, err)
		}
		if _, refused := refusalOf(t, cm); refused {
			t.Fatal("the node refused the header")
		}
		if nes := e.entriesAfter(node, nN); len(nes) != 1 || nes[0].name() != "chain/headers" {
			t.Fatalf("node: %d new entries after the header", len(nes))
		}
		if st := e.fact(node, "chain/tx/"+hexID(tk)); st == nil || st.record["status"] != "mined" || st.record["height"] != int64(3) {
			t.Fatalf("node fact: %v", st)
		}
		e.settle("ov1", time.Minute)
		evs := e.nodeEvents("ov1")
		if len(evs) != evN+1 {
			t.Fatalf("node events for ov1: %d, want %d", len(evs), evN+1)
		}
		chg := evs[len(evs)-1].record["changes"].([]any)
		c0 := chg[0].(map[string]any)
		h3hash := e.tr.hashAt(3)
		if len(chg) != 1 || c0["txid"] != hexID(tk) || c0["status"] != "mined" || c0["height"] != int64(3) ||
			c0["block"] != h3hash.String() || c0["offset"] != int64(1) {
			t.Fatalf("the mined event: %v", chg)
		}
		if e.tipN("ov1") != nO+1 {
			t.Fatalf("ov1: %d new entries after the header, want 1", e.tipN("ov1")-nO)
		}
		e.exactly("ov1")
		if v, p := e.verdict("ov1", tk); v != "admitted" || p != vp0 {
			t.Fatalf("the topic ran again: %q %v (was %v)", v, p, vp0)
		}

		// Placed: /admitted lists its block, the BUMP proves it on the test's headers; the totals moved.
		var adm struct {
			Blocks []struct {
				Height    int      `json:"height"`
				BlockHash string   `json:"blockHash"`
				Txids     []string `json:"txids"`
				Bump      string   `json:"bump"`
			} `json:"blocks"`
		}
		ar := e.get("/@ov1/overlay/admitted?topic=tm_demo")
		if ar.status != 200 || json.Unmarshal(ar.body, &adm) != nil || len(adm.Blocks) != 1 {
			t.Fatalf("/overlay/admitted: %s", ar)
		}
		bk := adm.Blocks[0]
		if bk.Height != 3 || bk.BlockHash != h3hash.String() || len(bk.Txids) != 1 || bk.Txids[0] != hexID(tk) {
			t.Fatalf("/overlay/admitted: %s", ar)
		}
		mp, err := transaction.NewMerklePathFromHex(bk.Bump)
		if err != nil {
			t.Fatal(err)
		}
		root, err := mp.ComputeRoot(tk.TxID())
		if ok, _ := e.tr.IsValidRootForHeight(ctx, root, 3); err != nil || !ok {
			t.Fatal("the BUMP of /overlay/admitted does not prove the block")
		}
		// The running total: one transaction mined at 3, its txid (internal byte order) the XOR.
		var tot struct {
			Genesis int `json:"genesisHeight"`
			Tip     int `json:"tipHeight"`
			Totals  []struct {
				Height int    `json:"height"`
				Count  int    `json:"count"`
				Total  string `json:"total"`
			} `json:"totals"`
		}
		tr := e.get("/@ov1/overlay/totals?topic=tm_demo")
		if json.Unmarshal(tr.body, &tot) != nil || tot.Genesis != 3 || tot.Tip != 3 || len(tot.Totals) != 1 ||
			tot.Totals[0].Height != 3 || tot.Totals[0].Count != 1 || tot.Totals[0].Total != hex.EncodeToString(tk.TxID()[:]) {
			t.Fatalf("/overlay/totals: %s", tr)
		}
		if m, _ := e.fact("ov1", "overlay/topic/state/tm_demo").record["mined"].(map[string]any); m == nil || m["count"] != int64(1) || !bytes.Equal(m["total"].([]byte), tk.TxID()[:]) {
			t.Fatalf("the state's mined total: %v", m)
		}

		// The lookup's BEEF now carries tk's proof.
		os := lookupOf(t, e.lookupJSON("ov1", map[string]any{"txid": hexID(tk), "outputIndex": 0, "topic": "tm_demo"}))
		if len(os) != 1 {
			t.Fatalf("lookup: %v", os)
		}
		sub := e.verifyBEEF(bytesOf(os[0].Beef))
		bf, _ := transaction.NewBeefFromBytes(bytesOf(os[0].Beef))
		if !sameTx(sub, tk) || bf.FindBump(hexID(tk)) == nil {
			t.Fatal("the lookup's BEEF does not carry the proof")
		}
		e.quiet()
	})
}
