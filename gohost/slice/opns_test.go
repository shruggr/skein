//go:build step5

// Not built: step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet (apptest.NotPorted).
// These tests drove the app over the chain node, which is gone (plan-chain-slice-go.md G5); they come
// back, ported or removed, with the app.

package slice

// The OpNS overlay app on the Go host (agent-env plans/opns-overlay/plan-opns-app-2.md, B P7): the
// whole host as host.Start makes it, the real kernel, the real chain node (SKEIN_CHAIN_DIR), the
// skein-opns app with the overlay engine it carries (SKEIN_OPNS_DIR: unset → skipped, set but
// unusable → failed), every request over real HTTP. The transactions are 33 real mainnet OpNS
// transactions (the app's src/fixtures/opns); each one this test calls mined is put in a regtest
// block of its own, made here, its header handed to the host. Nothing else is a fixture.
//
// SKEIN_OPNS_MEASURE=1 runs TestOpnsMeasure: the node's check of an unmined mint (the covenant run)
// and the whole submission, median of 5 per engine, on homes under /var/tmp. Reported, not gated.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

// The OpNS instance's handle and its callback event (skein-opns etc/app.json).
const (
	opnsHandle   = "opns"
	opnsCallback = "opns/chain"
)

// opnsFixtures: the app's mainnet transactions, each parsed once (so a merkle path or a source link
// set on one is the one every later BEEF carries).
type opnsFixtures struct {
	t    testing.TB
	byID map[chainhash.Hash]*transaction.Transaction
}

func loadOpnsFixtures(t testing.TB) *opnsFixtures {
	t.Helper()
	dir := filepath.Join(os.Getenv(apptest.OpnsEnv), "src", "fixtures", "opns")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("%s: the OpNS fixtures: %v", apptest.OpnsEnv, err)
	}
	f := &opnsFixtures{t: t, byID: map[chainhash.Hash]*transaction.Transaction{}}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".hex") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := transaction.NewTransactionFromHex(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		if tx.TxID().String()+".hex" != e.Name() {
			t.Fatalf("%s holds %s", e.Name(), tx.TxID())
		}
		f.byID[*tx.TxID()] = tx
	}
	if len(f.byID) != 33 {
		t.Fatalf("%d OpNS fixtures, want 33", len(f.byID))
	}
	return f
}

// tx: the fixture whose txid (display hex) starts with p.
func (f *opnsFixtures) tx(p string) *transaction.Transaction {
	f.t.Helper()
	var found *transaction.Transaction
	for id, tx := range f.byID {
		if strings.HasPrefix(id.String(), p) {
			if found != nil {
				f.t.Fatalf("two fixtures start %s", p)
			}
			found = tx
		}
	}
	if found == nil {
		f.t.Fatalf("no fixture starts %s", p)
	}
	return found
}

// link: tx's inputs carry their source transactions (the fixtures they spend), for its BEEF.
func (f *opnsFixtures) link(tx *transaction.Transaction) {
	f.t.Helper()
	for i, in := range tx.Inputs {
		src, ok := f.byID[*in.SourceTXID]
		if !ok {
			f.t.Fatalf("%s input %d: its source %s is no fixture", tx.TxID(), i, in.SourceTXID)
		}
		in.SourceTransaction = src
	}
}

// opnsEnv: a host with the node and one OpNS instance, claimed by the env's root and its topic and
// lookup registered (apptest.OpnsRegistrations: skein-opns 0.2.0 configures nothing; a topic is
// served only once root registers it), each a signed request handed in through the host's front.
func opnsEnv(t testing.TB, b enginetest.Backend, o opts) (*env, *opnsFixtures) {
	t.Helper()
	o.app = apptest.OpNS
	e := newEnv(t, b, o)
	fx := loadOpnsFixtures(t)
	if _, err := e.h.Maker().Create(context.Background(), opnsHandle, e.ovImage); err != nil {
		t.Fatal(err)
	}
	if err := apptest.SetUp(context.Background(), e.root, e.identity(opnsHandle), serveTo(e.h, opnsHandle), apptest.OpnsRegistrations); err != nil {
		t.Fatal(err)
	}
	return e, fx
}

// minedAlone: tx in a regtest block of its own, its header taken by the host.
func (e *env) minedAlone(tx *transaction.Transaction) {
	e.t.Helper()
	e.headers(e.mine(tx))
}

func (e *env) opnsSubmit(beef []byte) reply { e.t.Helper(); return e.post("/@opns/opns/submit", beef) }

// opnsSteak: the STEAK of tm_opns.
func opnsSteak(admit, retain string) string {
	return `{"tm_opns":{"outputsToAdmit":` + admit + `,"coinsToRetain":` + retain + `,"coinsRemoved":[]}}`
}

// opnsVerdict: the overlay's verdict fact on tx in the OpNS instance ("": none).
func (e *env) opnsVerdict(tx *transaction.Transaction) string {
	e.t.Helper()
	r := e.fact(opnsHandle, "opns/topic/tx/"+hexID(tx))
	if r == nil {
		return ""
	}
	v, _ := r.record["verdict"].(string)
	return v
}

// opnsSettled: the OpNS instance has logged its address's latest node event.
func (e *env) opnsSettled() {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := e.h.Deliver().WaitLatest(ctx, chain.WatchAddress(opnsHandle, opnsCallback)); err != nil {
		e.t.Fatal(err)
	}
}

// readIs: GET path answers status and exactly body.
func (e *env) readIs(path string, status int, body string) {
	e.t.Helper()
	r := e.get(path)
	if r.status != status || string(r.body) != body || r.typ != "application/json" {
		e.t.Fatalf("GET %s: %s (%s), want %d %s", path, r, r.typ, status, body)
	}
}

// unknownRefusal: the host's 422 for a subject tm_opns cannot judge, naming the lacking source.
func unknownRefusal(t testing.TB, r reply, lacking string) {
	t.Helper()
	h := errorOf(t, r, 422, "ERR_NOT_ADMITTED")
	if want := "Unknown: tm_opns: MissingParents: " + lacking; h.Description != want {
		t.Fatalf("description %q, want %q", h.Description, want)
	}
}

// opnsReads: step 8's reads, their exact bodies.
func (e *env) opnsReads(fx *opnsFixtures) {
	e.t.Helper()
	id := func(p string) string { return hexID(fx.tx(p)) }
	e.readIs("/@opns/opns/origin/shr", 200, `{"name":"shr","outpoint":"`+id("2b17a6c5")+`.2"}`)
	e.readIs("/@opns/opns/origin/bitcoinsa", 404, `{"error":"Name not registered"}`)
	e.readIs("/@opns/opns/mine/b", 200, `{"outpoint":"`+id("2320c9d7")+`.0","domain":""}`)
	e.readIs("/@opns/opns/mine/sq", 200, `{"outpoint":"`+id("613a8a5d")+`.0","domain":"s"}`)
	e.readIs("/@opns/opns/mine/shx", 200, `{"outpoint":"`+id("2b17a6c5")+`.0","domain":"sh"}`)
	e.readIs("/@opns/opns/mine/shrx", 200, `{"outpoint":"`+id("2b17a6c5")+`.1","domain":"shr"}`)
	e.readIs("/@opns/opns/mine/s", 404, `{"error":"No outpoint found"}`)
	body, _ := json.Marshal([]string{id("935e2a47") + "_2", id("2320c9d7") + ".1", id("4953bef7") + "_2"})
	r := e.post("/@opns/opns/origins", body)
	keys := []string{id("935e2a47") + ".2", id("2320c9d7") + ".1"}
	sort.Strings(keys)
	if want := fmt.Sprintf(`{"%s":true,"%s":true}`, keys[0], keys[1]); r.status != 200 || string(r.body) != want {
		e.t.Fatalf("origins: %s, want %s", r, want)
	}
}

// opnsVerifyBEEF: verifyBEEF with the test's headers taken as regtest's (go-sdk
// spv.WithActivationHeights, the zero heights: every rule active from the first block). verifyBEEF's
// tracker is taken as mainnet's by go-sdk, so a parent mined at a low regtest height counts as
// pre-Genesis there and the OpNS covenant (a 5.9 KB script, elements above 520 bytes) fails it.
func (e *env) opnsVerifyBEEF(b []byte) *transaction.Transaction {
	e.t.Helper()
	ctx := context.Background()
	tr := spv.WithActivationHeights(e.tr, scriptflag.ActivationHeights{})
	bf, err := transaction.NewBeefFromBytes(b)
	if err != nil {
		e.t.Fatalf("the BEEF does not parse: %v", err)
	}
	if ok, err := bf.Verify(ctx, tr, false); !ok || err != nil {
		e.t.Fatalf("the BEEF does not verify against the test's headers: %v %v", ok, err)
	}
	tx, err := transaction.NewTransactionFromBEEF(b)
	if err != nil {
		e.t.Fatal(err)
	}
	if ok, err := spv.Verify(ctx, tx, tr, nil); !ok || err != nil {
		e.t.Fatalf("spv.Verify of %s: %v %v", tx.TxID(), ok, err)
	}
	return tx
}

// opnsLookup: POST /@opns/opns/lookup {service: ls_opns, query}.
func (e *env) opnsLookup(query any) reply {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"service": "ls_opns", "query": query})
	r, err := e.do(context.Background(), "POST", "/@opns/opns/lookup", "application/json", b)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// The proof (B P7 steps 1-12): the rows; the genesis; a mint before its parent refused, nothing
// recorded; the parent, then the mint; repeats; a BEEF of two proven parents and an unmined mint (the
// node runs the covenant); two more unmined mints; a mint whose node parent never came; the reads;
// BRC-24 and /holds; the same read by host name; a proof; a stop and a start.
func TestOpns(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e, fx := opnsEnv(t, b, opts{})

		// 1. The rows once root claimed the instance and registered tm_opns and ls_opns (opnsEnv).
		if r := e.get("/@opns/opns/listTopicManagers"); r.status != 200 || !bytes.Contains(r.body, []byte(`"tm_opns"`)) {
			t.Fatalf("listTopicManagers: %s", r)
		}
		if r := e.get("/@opns/opns/listLookupServiceProviders"); r.status != 200 || !bytes.Contains(r.body, []byte(`"ls_opns"`)) {
			t.Fatalf("listLookupServiceProviders: %s", r)
		}

		// 2. The genesis (mined): output 0 admitted; it is the root frontier.
		g := fx.tx("58b7558e")
		e.minedAlone(g)
		sameJSON(t, e.opnsSubmit(e.beef(g)).body, opnsSteak("[0]", "[]"))
		e.readIs("/@opns/opns/mine/b", 200, `{"outpoint":"`+hexID(g)+`.0","domain":""}`)

		// 3. `j` (2b00ff12, mined) before its parent 935e2a47: refused, nothing recorded anywhere.
		m, j := fx.tx("935e2a47"), fx.tx("2b00ff12")
		e.minedAlone(j)
		nN, oN, bc := e.tipN(node), e.tipN(opnsHandle), e.rec.count()
		unknownRefusal(t, e.opnsSubmit(e.beef(j)), hexID(m))
		unknownRefusal(t, e.post("/@opns/opns/sync", e.beef(j)), hexID(m))
		if e.tipN(node) != nN || e.tipN(opnsHandle) != oN || e.rec.count() != bc {
			t.Fatal("the refused mint left something recorded")
		}
		if r := e.post("/@opns/opns/submitted", e.beef(j)); r.status != 404 {
			t.Fatalf("submitted of the refused mint: %s", r)
		}

		// 4. `s` (935e2a47, mined), then `j` again: both admitted; the repeat answers the same.
		e.minedAlone(m)
		mintSteak := opnsSteak("[0,1,2]", "[0]")
		sameJSON(t, e.opnsSubmit(e.beef(m)).body, mintSteak)
		sameJSON(t, e.opnsSubmit(e.beef(j)).body, mintSteak)
		nN = e.tipN(node)
		r := e.opnsSubmit(e.beef(m))
		sameJSON(t, r.body, mintSteak)
		if e.tipN(node) != nN {
			t.Fatal("the repeat wrote at the node")
		}

		// 5. One BEEF: `sh`'s mint 29ad92e0 (proven), the funding 0d5b5b63 (proven), `shr`'s mint
		// 2b17a6c5 unmined (the node runs its covenant input). One node entry, one instance entry.
		sh, shr := fx.tx("29ad92e0"), fx.tx("2b17a6c5")
		e.minedAlone(sh)
		e.minedAlone(fx.tx("0d5b5b63"))
		fx.link(shr)
		nN, oN, bc = e.tipN(node), e.tipN(opnsHandle), e.rec.count()
		sameJSON(t, e.opnsSubmit(e.beef(shr)).body, mintSteak)
		e.opnsSettled()
		if e.tipN(node) != nN+1 || e.tipN(opnsHandle) != oN+1 {
			t.Fatalf("node +%d, instance +%d entries; want +1, +1", e.tipN(node)-nN, e.tipN(opnsHandle)-oN)
		}
		if e.opnsVerdict(sh) != "admitted" || e.opnsVerdict(shr) != "admitted" {
			t.Fatalf("verdicts %q %q", e.opnsVerdict(sh), e.opnsVerdict(shr))
		}
		if got := e.rec.all()[bc:]; len(got) != 1 || !bytes.Equal(got[0].Raw, shr.Bytes()) {
			t.Fatalf("broadcasts %d, want shr's alone", len(got))
		}

		// 6. Two more unmined mints, their fundings proven: `sc` (613a8a5d, on `s` restated by 29ad92e0)
		// and `a` (2320c9d7, on the root restated by 2b00ff12).
		for _, p := range []string{"613a8a5d", "2320c9d7"} {
			tx := fx.tx(p)
			e.minedAlone(fx.byID[*tx.Inputs[1].SourceTXID])
			fx.link(tx)
			sameJSON(t, e.opnsSubmit(e.beef(tx)).body, mintSteak)
		}

		// 7. `bitcoinsa` (4953bef7, mined): its node parent never came — refused, nothing recorded.
		bsa := fx.tx("4953bef7")
		e.minedAlone(bsa)
		nN, oN = e.tipN(node), e.tipN(opnsHandle)
		unknownRefusal(t, e.opnsSubmit(e.beef(bsa)), bsa.Inputs[0].SourceTXID.String())
		if e.tipN(node) != nN || e.tipN(opnsHandle) != oN {
			t.Fatal("bitcoinsa left something recorded")
		}

		// 8. The reads, exact bodies.
		e.opnsSettled()
		e.opnsReads(fx)

		// 9. BRC-24: the origin of `shr` as an output-list whose BEEF verifies (go-sdk, against this
		// test's headers: the unmined mint's covenant and its proven parents); /holds names its BEEF.
		outs := lookupOf(t, e.opnsLookup(map[string]any{"type": "origin", "name": "shr"}))
		if len(outs) != 1 || outs[0].OutputIndex != 2 || !sameTx(e.opnsVerifyBEEF(bytesOf(outs[0].Beef)), shr) {
			t.Fatalf("lookup origin shr: %+v", outs)
		}
		if mo := lookupOf(t, e.opnsLookup(map[string]any{"type": "mine", "name": "shrx"})); len(mo) != 1 || mo[0].OutputIndex != 1 {
			t.Fatalf("lookup mine shrx: %+v", mo)
		}
		hr := e.get("/@opns/opns/holds?txid=" + hexID(shr))
		var held struct {
			Beef string `json:"beef"`
		}
		if hr.status != 200 || json.Unmarshal(hr.body, &held) != nil || held.Beef == "" {
			t.Fatalf("holds: %s", hr)
		}
		hb, _ := hex.DecodeString(held.Beef)
		if !sameTx(e.opnsVerifyBEEF(hb), shr) {
			t.Fatal("holds: another subject")
		}

		// 10. The same read by host name: opns.localhost, the path as sent.
		req, _ := http.NewRequest("GET", e.base+"/opns/mine/b", nil)
		req.Host = "opns.localhost"
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		hbody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if want := `{"outpoint":"` + hexID(fx.tx("2320c9d7")) + `.0","domain":""}`; resp.StatusCode != 200 || string(hbody) != want {
			t.Fatalf("by host name: %d %s", resp.StatusCode, hbody)
		}

		// 11. A block with `shr`'s mint and its proof: the instance hears `mined`; the reads stand; the
		// lookup's BEEF now carries the BUMP.
		e.minedAlone(shr)
		c, err := e.h.Chain().OfferProof(context.Background(), chain.Proof{Txid: hexID(shr), Path: shr.MerklePath.Bytes()})
		if err != nil {
			t.Fatal(err)
		}
		if why, refused := refusalOf(t, c); refused {
			t.Fatalf("the proof: %s", why)
		}
		e.opnsSettled()
		minedHeard := false
		for _, ev := range e.events(node, chain.WatchAddress(opnsHandle, opnsCallback)) {
			for _, ch := range ev.record["changes"].([]any) {
				cm := ch.(map[string]any)
				if cm["txid"] == hexID(shr) && cm["status"] == "mined" {
					minedHeard = true
				}
			}
		}
		if !minedHeard {
			t.Fatal("no mined event for shr's mint")
		}
		e.opnsReads(fx)
		outs = lookupOf(t, e.opnsLookup(map[string]any{"type": "origin", "name": "shr"}))
		if bf, err := transaction.NewBeefFromBytes(bytesOf(outs[0].Beef)); err != nil || len(bf.BUMPs) == 0 {
			t.Fatalf("the lookup's BEEF after the proof: %v", err)
		}
		e.opnsVerifyBEEF(bytesOf(outs[0].Beef))

		// 12. A stop and a start on the same home: the same answers, no new instance entry.
		oN = e.tipN(opnsHandle)
		e.stop()
		e.start()
		e.opnsReads(fx)
		if e.tipN(opnsHandle) != oN {
			t.Fatalf("the instance's log moved over a restart: %d → %d", oN, e.tipN(opnsHandle))
		}
	})
}

// ------------------------------------------------------------------ the measurement

// registerArrival: the node's register arrival as the host's chain service builds it
// (gohost/chain/chain.go registerArrival; C1's contract), for a CHECK on a view of the node.
func registerArrival(handle, callback string, body []byte) map[string]any {
	now := time.Now()
	return map[string]any{
		"request": map[string]any{"kind": "request", "payload": map[string]any{
			"method":  "POST",
			"path":    "/chain/register",
			"query":   "?watcher=" + url.QueryEscape(handle) + "&callback=" + url.QueryEscape(callback),
			"headers": map[string]any{},
			"body":    body,
		}},
		"time":    []any{now.Unix(), int64(now.Nanosecond())},
		"service": "chain",
	}
}

// TestOpnsMeasure: for step 5's BEEF (an unmined mint over two proven parents), the node's CHECK of
// its registration alone (on a view of the node: the BEEF's proof and the covenant script run) and
// the whole submission over HTTP, each the median of 5 fresh hosts per engine, homes under /var/tmp.
func TestOpnsMeasure(t *testing.T) {
	if os.Getenv("SKEIN_OPNS_MEASURE") != "1" {
		t.Skip("SKEIN_OPNS_MEASURE=1 runs the OpNS measurement")
	}
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		var checks, submits []time.Duration
		var fuel []any
		for i := 0; i < 5; i++ {
			e, fx := opnsEnv(t, b, opts{disk: true})
			g, m, sh, shr := fx.tx("58b7558e"), fx.tx("935e2a47"), fx.tx("29ad92e0"), fx.tx("2b17a6c5")
			for _, tx := range []*transaction.Transaction{g, m, sh, fx.tx("0d5b5b63")} {
				e.minedAlone(tx)
			}
			e.opnsSubmit(e.beef(g))
			e.opnsSubmit(e.beef(m))
			fx.link(shr)
			beef := e.beef(shr)
			var rep kernel.Reply
			t0 := time.Now()
			if err := e.h.Pool().View(context.Background(), node, func(c *pool.Call) error {
				var err error
				rep, err = c.Check(registerArrival(opnsHandle, opnsCallback, beef))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			checks = append(checks, time.Since(t0))
			fs, err := dagcbor.Fields(rep.OK)
			if err != nil || fs["ready"] == nil {
				t.Fatalf("the node's check: %v %v %s", err, rep.Error, rep.OK)
			}
			if rm, err := dagcbor.Map(fs["ready"]); err == nil {
				fuel = append(fuel, rm["fuel"])
			}
			t1 := time.Now()
			r := e.opnsSubmit(beef)
			submits = append(submits, time.Since(t1))
			sameJSON(t, r.body, opnsSteak("[0,1,2]", "[0]"))
			e.stop()
		}
		t.Logf("OPNSRESULT %s node check (view, the covenant run) median of 5: %v (all %v); fuels %v of the call allowance 10000000000", b.Name, durMedian(checks), checks, fuel)
		t.Logf("OPNSRESULT %s the whole submission over HTTP median of 5: %v (all %v)", b.Name, durMedian(submits), submits)
	})
}
