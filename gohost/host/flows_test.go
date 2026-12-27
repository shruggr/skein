package host

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// hostErr: the host's JSON error body.
func hostErr(t testing.TB, r reply) (status, code, desc string) {
	t.Helper()
	var b struct{ Status, Code, Description string }
	if err := json.Unmarshal(r.body, &b); err != nil {
		t.Fatalf("not the host's JSON (%v): %s", err, r)
	}
	return b.Status, b.Code, b.Description
}

func wantErr(t testing.TB, r reply, status int, code string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("want %d %s, got %s", status, code, r)
	}
	if s, c, _ := hostErr(t, r); s != "error" || c != code {
		t.Fatalf("want %d %s, got %s", status, code, r)
	}
}

// The host's own answers: a path that names no instance, a made instance the host was not told to run,
// a signed request.
func TestHostAnswers(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		v.app("leftover", false) // made, not started: the host does not run it
		wantErr(t, v.get("/nothing"), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.get("/@"), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.get("/@nobody/x"), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.get("/@app%2Fx/read"), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.get("/@leftover/read"), 404, "ERR_NO_INSTANCE")
		r, err := v.do(context.Background(), "GET", "/@app/read", nil, map[string]string{"X-Bsv-Auth-Nonce": "x"})
		if err != nil {
			t.Fatal(err)
		}
		wantErr(t, r, 400, "ERR_AUTH_MALFORMED") // WP-H9: the module gathers the x-bsv-auth-* headers; one alone is malformed
		// the kernel's own refusals, written in the host's shape
		wantErr(t, v.get("/@app/nothing"), 404, "ERR_NOT_FOUND")
	})
}

// A read row's answer, as the kernel gave it (status, type, body); a committed request's answer; a
// waiting thread answered later, once its fact `kernel/thread/<thread>` is handed over (design 2d):
// it waits on a signing thread (its one step asks the instance's wallet).
func TestReadAndAnswer(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 20 * time.Second})
		v.app("app", true)
		r := v.get("/@app/read?x=1")
		if r.status != 200 || r.header.Get("Content-Type") != "" {
			t.Fatalf("%s %v", r, r.header)
		}
		if m, err := dagcbor.Map(r.body); err != nil || m["read"] != "/read" {
			t.Fatalf("%v %v", m, err)
		}
		r = v.post("/@app/ping", []byte("hi"))
		if r.status != 200 || r.header.Get("Content-Type") != "application/cbor" {
			t.Fatalf("%s %v", r, r.header)
		}
		if m, err := dagcbor.Map(r.body); err != nil || m["path"] != "/ping" || !bytes.Equal(m["body"].([]byte), []byte("hi")) {
			t.Fatalf("%v %v", m, err)
		}
		// A request waits on the signing thread its step started (its one step asks the instance's
		// wallet); its client is answered once its thread has ended.
		v.waitApp("sg")
		waited(t, v.post("/@sg/fieldsrun-sign", waitFrame))
	})
}

// 7.3-9 THE WAIT AT 0 (the default): no limit of the host's. A request whose thread ends long after
// the request timeout (here 500 ms: the server's ReadTimeout, and WriteTimeout 500 ms + WriteMargin)
// is answered when its thread ends — its write given WriteMargin from then. The thread waits on a
// signing thread whose one step is held at its wallet frame, released after 11.5 s.
func TestAnswerWaitNone(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		seen := newSignSeen()
		v := newEnv(t, seen.backend(b), opt{reqTimeout: 500 * time.Millisecond})
		v.waitApp("sg")
		reached, release := seen.hold(waitFrame)
		defer release()
		got := make(chan reply, 1)
		start := time.Now()
		// One connection, never reused (so net/http resends nothing on a connection the server cut).
		hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		go func() {
			resp, err := hc.Post(v.base+"/@sg/fieldsrun-sign", "application/octet-stream", bytes.NewReader(waitFrame))
			if err != nil {
				got <- reply{status: -1, body: []byte(err.Error())}
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				got <- reply{status: -1, body: []byte(err.Error())}
				return
			}
			got <- reply{resp.StatusCode, resp.Header, b}
		}()
		select {
		case <-reached:
		case <-time.After(15 * time.Second):
			t.Fatal("the signing step was not reached")
		}
		held := 500*time.Millisecond + front.WriteMargin + time.Second
		select {
		case r := <-got:
			t.Fatalf("answered while the thread waits: %s", r)
		case <-time.After(time.Until(start.Add(held))):
		}
		release()
		select {
		case r := <-got:
			waited(t, r)
		case <-time.After(15 * time.Second):
			t.Fatal("the request was not answered when its thread ended")
		}
		if v.h.Front().Waiting() != 0 {
			t.Fatalf("a waiter left: %d", v.h.Front().Waiting())
		}
	})
}

// 7.3-9 A SET WAIT: a request whose thread does not end within -answer-wait is answered 504
// ERR_TIMEOUT, plain — a signed request's too (no x-bsv-auth-* header) — and its waiter let go; its
// thread is recorded and goes on; the host goes on. (Nothing waits for an answer from outside since
// kernel-app stage 8: the request waits on a thread that is never due, stillApp.)
func TestAnswerTimeout(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 300 * time.Millisecond})
		v.app("app", true)
		still := v.stillApp("sg")
		start := time.Now()
		tip := v.tipOf("sg")
		r := v.post("/@sg/awaitthread", still)
		if time.Since(start) < 300*time.Millisecond {
			t.Fatalf("%s after %v", r, time.Since(start))
		}
		wantErr(t, r, 504, "ERR_TIMEOUT")
		if v.tipOf("sg") == tip {
			t.Fatal("the request was not recorded")
		}
		if v.h.Front().Waiting() != 0 {
			t.Fatalf("a waiter left: %d", v.h.Front().Waiting())
		}
		c := v.client()
		sr := c.fetch(t, "POST", v.at("sg", "/awaitthread"), "application/octet-stream", still)
		wantErr(t, sr, 504, "ERR_TIMEOUT")
		if signedReply(sr) {
			t.Fatalf("the timeout to a signed request is signed: %v", sr.header)
		}
		if r := v.post("/@app/ping", nil); r.status != 200 {
			t.Fatal(r)
		}
	})
}

// No recheck, one step at a time (design-agreed-2026-12-05 2b, 2b-2; plan-ka-onestep): two /spend
// checked on one state (the row's check `unspent` reads next/spent: absent for both) both commit —
// the held turn fixes that order: both COMMITs wait behind it and land before either handler's due
// call — and the handlers decide over the state each reads: one writes next/spent and answers 200,
// the other reads it and answers 409 {code: ERR_SPENT}, writing nothing. Each client is answered
// from its own thread's ending step; next/spent is written once. Which request gets which is not
// fixed here.
func TestSpendAgain(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		release := hold(t, v, "app")
		var wg sync.WaitGroup
		got := make([]reply, 2)
		// Two requests, each its own body (the same request twice is one thread, kernel-app stage 1).
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[i], _ = v.do(context.Background(), "POST", "/@app/spend", []byte(fmt.Sprint(i)), nil)
			}()
		}
		time.Sleep(time.Second)
		release()
		wg.Wait()
		ok, refused := 0, 0
		for _, r := range got {
			switch r.status {
			case 200:
				ok++
			case 409:
				if m, err := dagcbor.Map(r.body); err == nil && m["code"] == "ERR_SPENT" {
					refused++
				}
			}
		}
		if ok != 1 || refused != 1 {
			t.Fatalf("%v", got)
		}
		if err := v.h.Pool().View(context.Background(), "app", func(s store.View) error {
			if n := len(versionsOf(t, s, "kernel/head/next/spent")); n != 1 {
				t.Fatalf("next/spent written %d times", n)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// hold: a job holding h's turn until the returned func is called.
func hold(t testing.TB, v *env, h string) func() {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	go v.h.Pool().Job(context.Background(), h, func(*pool.Writer) error { close(in); <-out; return nil })
	<-in
	var once sync.Once
	return func() { once.Do(func() { close(out) }) }
}

// aloneBEEF: a BEEF holding tx's raw bytes only (its parents not carried).
func aloneBEEF(t testing.TB, tx *transaction.Transaction) []byte {
	t.Helper()
	b := transaction.NewBeefV1()
	if _, err := b.MergeRawTx(tx.Bytes(), nil); err != nil {
		t.Fatal(err)
	}
	out, err := b.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// submitTo: POST body to h's /overlay/submit naming topics in x-topics ("" none).
func (v *env) submitTo(h, topics string, body []byte) reply {
	v.t.Helper()
	hd := map[string]string{"content-type": "application/octet-stream"}
	if topics != "" {
		hd["x-topics"] = topics
	}
	r, err := v.do(context.Background(), "POST", "/@"+h+"/overlay/submit", body, hd)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

// Submissions through the real overlay (its chain app installed first): the STEAK, the subject
// followed and broadcast once; what the first submit causes after its answer lands before the log is
// read (its parent, mined, recorded proven: the chain-status service's proof message and the steps it
// makes, settled); a repeat (the same request: one thread) gets the same STEAK, is not
// logged again and not broadcast again; another spend of the same funding output (not a coin of the
// topic), neither proven, lands too, broadcast; an unproven spend of a coin the topic's live spender
// holds is refused (409 ERR_SPENT), nothing logged, nothing broadcast; nothing to do (no
// hosted topic named, or nothing taken) is answered by the overlay's check, nothing logged, nothing
// broadcast; a topic that cannot judge refuses (422 ERR_NOT_ADMITTED), nothing logged; an unhosted
// named topic is passed over; a body that is not a BEEF is the BEEF type's 400 ERR_BEEF; a root row
// unsigned the kernel's 401.
func TestOverlaySubmit(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.overlay("ov")
		f := v.chain.Fund(3)
		v.headers(v.chain.Mine(f))
		tok := v.chain.Spend(f, 0, 1000, v.chain.DemoLock())
		token := chaintest.BEEF(t, tok)
		r := v.submitTo("ov", "tm_demo", token)
		if r.status != 200 || r.header.Get("Content-Type") != "application/json" || !has(r.body, `"tm_demo":{"outputsToAdmit":[0],"coinsToRetain":[],"coinsRemoved":[]}`) {
			t.Fatalf("%s", r)
		}
		t.Logf("STEAK %s", r.body)
		if v.recorded() != 1 {
			t.Fatalf("broadcasts %d", v.recorded())
		}
		v.waitProof("ov", *f.TxID())
		v.settled()
		before := v.logOf("ov")
		again := v.submitTo("ov", "tm_demo", token)
		if again.status != 200 || !bytes.Equal(again.body, r.body) {
			t.Fatalf("repeat %s", again)
		}
		if v.logOf("ov") != before {
			t.Fatal("the repeat was logged")
		}
		if v.recorded() != 1 {
			t.Fatalf("the repeat broadcast: %d", v.recorded())
		}
		// The same transaction named with another topic as well: tm_demo's entry from its admit fact.
		both := v.submitTo("ov", "tm_elsewhere,tm_demo,tm_chain_demo", token)
		if both.status != 200 || has(both.body, "tm_elsewhere") || !has(both.body, `"tm_demo":{"outputsToAdmit":[0]`, `"tm_chain_demo":{"outputsToAdmit":[0]`) {
			t.Fatalf("named with another topic: %s", both)
		}
		other := tokenOf(t, v, f, 0, 2) // the same funding output, spent again: not a coin of the topic
		if r := v.submitTo("ov", "tm_demo", other); r.status != 200 || !has(r.body, `"outputsToAdmit":[0]`) {
			t.Fatalf("a spend outside the topic: %s", r)
		}
		if v.recorded() != 2 {
			t.Fatalf("its broadcast: %d", v.recorded())
		}
		// The token's coin spent (taken: coinsRemoved), then an unproven rival spend of it: refused.
		spend := v.chain.Spend(tok, 0, 900, nil)
		if r := v.submitTo("ov", "tm_demo", chaintest.BEEF(t, spend)); r.status != 200 || !has(r.body, `"coinsRemoved":[0]`) {
			t.Fatalf("the coin's spend: %s", r)
		}
		if v.recorded() != 3 {
			t.Fatalf("the spend's broadcast: %d", v.recorded())
		}
		v.settled()
		before = v.logOf("ov")
		rival := v.chain.Spend(tok, 0, 800, nil)
		r = v.submitTo("ov", "tm_demo", chaintest.BEEF(t, rival))
		wantErr(t, r, 409, "ERR_SPENT")
		if _, _, d := hostErr(t, r); !strings.Contains(d, "InputSpent: input "+tok.TxID().String()+".0 is already spent by "+spend.TxID().String()) {
			t.Fatalf("the unproven rival: %s", r)
		}
		if v.logOf("ov") != before || v.recorded() != 3 {
			t.Fatalf("the unproven rival was logged or broadcast (%d)", v.recorded())
		}
		// Nothing to do: answered by the check, nothing logged, nothing broadcast.
		v.settled()
		before = v.logOf("ov")
		plain := chaintest.BEEF(t, v.chain.Spend(f, 1, 900, nil))
		if r := v.submitTo("ov", "", plain); r.status != 200 || string(r.body) != "{}" {
			t.Fatalf("no topic named: %s", r)
		}
		if r := v.submitTo("ov", "tm_elsewhere", plain); r.status != 200 || string(r.body) != "{}" {
			t.Fatalf("no hosted topic named: %s", r)
		}
		if r := v.submitTo("ov", "tm_demo", plain); r.status != 200 || string(r.body) != `{"tm_demo":{"outputsToAdmit":[],"coinsToRetain":[],"coinsRemoved":[]}}` {
			t.Fatalf("nothing taken: %s", r)
		}
		if v.logOf("ov") != before || v.recorded() != 3 {
			t.Fatalf("nothing to do was logged or broadcast (%d)", v.recorded())
		}
		// A topic that cannot judge: tm_chain_demo, a child whose parent it cannot read.
		child := v.chain.Spend(f, 2, 900, nil)
		grand := v.chain.Spend(child, 0, 800, nil)
		r = v.submitTo("ov", "tm_chain_demo", aloneBEEF(t, grand))
		wantErr(t, r, 422, "ERR_NOT_ADMITTED")
		if _, _, d := hostErr(t, r); !strings.Contains(d, "Unknown: tm_chain_demo: MissingParents: "+child.TxID().String()) {
			t.Fatalf("%s", r)
		}
		if v.logOf("ov") != before || v.recorded() != 3 {
			t.Fatal("a refusal was logged or broadcast")
		}
		wantErr(t, v.submitTo("ov", "tm_demo", []byte("not a beef")), 400, "ERR_BEEF")
		wantErr(t, v.post("/@ov/overlay/register", nil), 401, "ERR_UNAUTHORIZED")
		// a read row of the overlay
		if r := v.get("/@ov/overlay/listTopicManagers"); r.status != 200 || !has(r.body, "tm_demo", "tm_chain_demo") {
			t.Fatalf("%s", r)
		}
		// the lookup: ls_demo's answer, each output's BEEF from the instance's chain/tx
		lr, err := v.do(context.Background(), "POST", "/@ov/overlay/lookup", []byte(`{"service":"ls_demo","query":{"topic":"tm_demo"}}`), map[string]string{"content-type": "application/json"})
		if err != nil || lr.status != 200 || !has(lr.body, `"type":"output-list"`, `"outputIndex":0`) {
			t.Fatalf("lookup %s %v", lr, err)
		}
	})
}

// beefV2: tx's BEEF, version 2 (its unproven ancestors carried, each proven one with its BUMP).
func beefV2(t testing.TB, tx *transaction.Transaction) []byte {
	t.Helper()
	b, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	out, err := b.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// inside: POST body to h's /inside/take (the fixture app inside) with query q and x-topics topics.
func (v *env) inside(h, q, topics string, body []byte) reply {
	v.t.Helper()
	hd := map[string]string{"content-type": "application/octet-stream"}
	if topics != "" {
		hd["x-topics"] = topics
	}
	path := "/@" + h + "/inside/take"
	if q != "" {
		path += "?" + q
	}
	r, err := v.do(context.Background(), "POST", path, body, hd)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

// outcome: one request's outcome as inside answers it: its done value's status and body.
type outcome struct {
	status int64
	body   []byte
}

// outcomesOf: inside's answer (200 dag-cbor {outcomes: [{value: {status, body, …}}]}), each a done
// value (a failed one fails the test).
func outcomesOf(t testing.TB, r reply) []outcome {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("inside: %s", r)
	}
	m, err := dagcbor.Map(r.body)
	if err != nil {
		t.Fatalf("inside's answer: %v", err)
	}
	var out []outcome
	for _, o := range m["outcomes"].([]any) {
		om := o.(map[string]any)
		val, ok := om["value"].(map[string]any)
		if !ok {
			t.Fatalf("an outcome not a done value: %v", om)
		}
		b, _ := val["body"].([]byte)
		out = append(out, outcome{status: val["status"].(int64), body: b})
	}
	return out
}

// latestUnder: h's latest facts under prefix, name → content ID.
func (v *env) latestUnder(h, prefix string) map[string]string {
	v.t.Helper()
	out := map[string]string{}
	if err := v.h.Pool().View(context.Background(), h, func(s store.View) error {
		fs, err := store.LatestUnder(s, prefix)
		for _, f := range fs {
			out[f.Name] = f.Record.String()
		}
		return err
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// sameOverlayFacts: the admit and spent facts of tm_demo in a and b, names and content IDs alike (an
// admit fact among them).
func (v *env) sameOverlayFacts(a, b string) {
	v.t.Helper()
	for _, p := range []string{"overlay/admit/tm_demo/", "overlay/spent/tm_demo/"} {
		x, y := v.latestUnder(a, p), v.latestUnder(b, p)
		if (p == "overlay/admit/tm_demo/" && len(x) == 0) || fmt.Sprint(x) != fmt.Sprint(y) {
			v.t.Fatalf("%s: %s %v, %s %v", p, a, x, b, y)
		}
	}
}

// A step's request, end to end: the fixture app inside (installed beside the chain and overlay
// apps) takes a BEEF on its own row (chain.beef) and hands each transaction it carries on to
// /overlay/submit from a step, one per step, the body the Subject envelope over the same pointer
// record, waiting on each. Each answer is what a client posting the same transaction to an instance
// of the overlay alone (ref) gets: the STEAK, the same admit and spent facts; a check's own answer
// and a refusal as they are; a root row 401; over a V1 BEEF, 500 ERR_CHECK (no Subject BEEF of one).
func TestOverlaySubmitFromAStep(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.overlay("ref")
		v.overlayInside("ov")
		f := v.chain.Fund(6)
		v.headers(v.chain.Mine(f))
		// One transaction.
		tok := v.chain.Spend(f, 0, 1000, v.chain.DemoLock())
		token := beefV2(t, tok)
		r := v.submitTo("ref", "tm_demo", token)
		if r.status != 200 || !has(r.body, `"tm_demo":{"outputsToAdmit":[0]`) {
			t.Fatalf("ref: %s", r)
		}
		// Every transaction the BEEF carries with its bytes, in wire order: the funding transaction
		// (proven; nothing for the topic: the empty STEAK, as ref answers it), then the token.
		got := outcomesOf(t, v.inside("ov", "", "tm_demo", token))
		if fr := v.submitTo("ref", "tm_demo", beefV2(t, f)); len(got) != 2 || got[0].status != 200 || !bytes.Equal(got[0].body, fr.body) {
			t.Fatalf("ov: %v, ref (the funding transaction): %s", got, fr)
		}
		got = got[1:]
		if len(got) != 1 || got[0].status != 200 || !bytes.Equal(got[0].body, r.body) {
			t.Fatalf("ov: %v, ref: %s", got, r)
		}
		v.sameOverlayFacts("ref", "ov")
		for _, h := range []string{"ref", "ov"} {
			if !v.txHeld(h, *tok.TxID()) {
				t.Fatalf("%s: chain/tx of the token is not the transaction", h)
			}
		}
		if v.recorded() != 1 {
			t.Fatalf("broadcasts %d", v.recorded())
		}
		// Two transfers in one BEEF (a token and its spend): handed on in order, each answered as ref
		// answers the two posted one by one.
		tok2 := v.chain.Spend(f, 1, 1000, v.chain.DemoLock())
		sp2 := v.chain.Spend(tok2, 0, 900, nil)
		r1 := v.submitTo("ref", "tm_demo", beefV2(t, tok2))
		r2 := v.submitTo("ref", "tm_demo", beefV2(t, sp2))
		if r1.status != 200 || r2.status != 200 || !has(r2.body, `"coinsRemoved":[0]`) {
			t.Fatalf("ref: %s / %s", r1, r2)
		}
		got = outcomesOf(t, v.inside("ov", "txids="+tok2.TxID().String()+","+sp2.TxID().String(), "tm_demo", beefV2(t, sp2)))
		if len(got) != 2 || got[0].status != 200 || !bytes.Equal(got[0].body, r1.body) || got[1].status != 200 || !bytes.Equal(got[1].body, r2.body) {
			t.Fatalf("ov: %v, ref: %s / %s", got, r1, r2)
		}
		v.sameOverlayFacts("ref", "ov")
		// Both transfers recorded (inside's own row recorded each raw transaction of the BEEF).
		if !v.txHeld("ov", *tok2.TxID()) || !v.txHeld("ov", *sp2.TxID()) {
			t.Fatal("ov: chain/tx of the transfers")
		}
		// Nothing taken: the overlay's check answers itself, as it does ref.
		ptx := v.chain.Spend(f, 2, 900, nil)
		plain := beefV2(t, ptx)
		rr := v.submitTo("ref", "tm_demo", plain)
		got = outcomesOf(t, v.inside("ov", "txids="+ptx.TxID().String(), "tm_demo", plain))
		if len(got) != 1 || got[0].status != int64(rr.status) || !bytes.Equal(got[0].body, rr.body) {
			t.Fatalf("ov: %v, ref: %s", got, rr)
		}
		// A transaction the BEEF does not carry: its link was not handed to the step, so the request
		// is not made (the import fails; inside's step fails with it).
		if r := v.inside("ov", "txids="+tok.TxID().String(), "tm_demo", plain); r.status != 500 || !has(r.body, "request: the ID ", "was not handed to this step") {
			t.Fatalf("a txid not carried: %s", r)
		}
		// The token's coin spent (coinsRemoved), as ref answers it; then an unproven rival spend of it:
		// inside's own row takes it (chain.beef records it there), and the overlay's check refuses the
		// step's request as it refuses ref's (409 ERR_SPENT, the same body): the request's thread ends
		// with that answer; no overlay fact of the rival in ov.
		sp := v.chain.Spend(tok, 0, 900, nil)
		rs := v.submitTo("ref", "tm_demo", beefV2(t, sp))
		got = outcomesOf(t, v.inside("ov", "txids="+sp.TxID().String(), "tm_demo", beefV2(t, sp)))
		if rs.status != 200 || !has(rs.body, `"coinsRemoved":[0]`) || len(got) != 1 || !bytes.Equal(got[0].body, rs.body) {
			t.Fatalf("the coin's spend: ov %v, ref %s", got, rs)
		}
		v.sameOverlayFacts("ref", "ov")
		rtx := v.chain.Spend(tok, 0, 800, nil)
		rival := beefV2(t, rtx)
		rr = v.submitTo("ref", "tm_demo", rival)
		wantErr(t, rr, 409, "ERR_SPENT")
		got = outcomesOf(t, v.inside("ov", "txids="+rtx.TxID().String(), "tm_demo", rival))
		if len(got) != 1 || got[0].status != 409 || !bytes.Equal(got[0].body, rr.body) {
			t.Fatalf("the rival: ov %v, ref %s", got, rr)
		}
		if _, ok := v.latestRecord("ov", "overlay/admit/tm_demo/"+rtx.TxID().String()); ok {
			t.Fatal("the rival was admitted in ov")
		}
		v.sameOverlayFacts("ref", "ov")
		// A root row: the kernel's 401, recorded as the request's end.
		got = outcomesOf(t, v.inside("ov", "to=/overlay/register", "tm_demo", beefV2(t, v.chain.Spend(f, 3, 900, nil))))
		for _, o := range got {
			if o.status != 401 || !has(o.body, `"ERR_UNAUTHORIZED"`) {
				t.Fatalf("a root row: %v", got)
			}
		}
		// A V1 BEEF: no Subject BEEF over it; the route's read back fails, for each transaction.
		got = outcomesOf(t, v.inside("ov", "", "tm_demo", chaintest.BEEF(t, v.chain.Spend(f, 4, 900, v.chain.DemoLock()))))
		for _, o := range got {
			if o.status != 500 || !has(o.body, `"ERR_CHECK"`) {
				t.Fatalf("a V1 BEEF: %v", got)
			}
		}
		if len(got) == 0 {
			t.Fatal("a V1 BEEF: no outcome")
		}
	})
}

// A topic manager and a lookup service of ANOTHER installed app: the test app guest (skein-overlay
// test/guest, its own manifest and name, its programs built on the overlay's modules topic and
// lookup) installed beside the unchanged overlay app and registered by root as guest.topic and
// guest.lookup. A submission naming tm_guest is judged by guest.topic and admitted; guest.lookup is
// told, and its fact lands under ITS app's name (guest/seen/…); /overlay/lookup asks it and answers
// the output.
func TestOverlayGuestApp(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.overlayGuest("ov")
		f := v.chain.Fund(1)
		v.headers(v.chain.Mine(f))
		tx := v.chain.Spend(f, 0, 900, nil)
		r := v.submitTo("ov", "tm_guest", chaintest.BEEF(t, tx))
		if r.status != 200 || !has(r.body, `"tm_guest":{"outputsToAdmit":[0],"coinsToRetain":[],"coinsRemoved":[]}`) {
			t.Fatalf("the STEAK: %s", r)
		}
		if reg, ok := v.latestRecord("ov", "overlay/topic/registered/tm_guest"); !ok || reg["program"] != "guest.topic" {
			t.Fatalf("the registration: %v", reg)
		}
		if _, ok := v.latestRecord("ov", "overlay/admit/tm_guest/"+tx.TxID().String()); !ok {
			t.Fatal("no admit fact")
		}
		seen := "guest/seen/tm_guest/" + tx.TxID().String() + ".0000000000"
		if rec, ok := v.latestRecord("ov", seen); !ok || rec["state"] != "admitted" {
			t.Fatalf("guest's fact %s: %v %v", seen, rec, ok)
		}
		if _, ok := v.latestRecord("ov", "overlay/seen/tm_guest/"+tx.TxID().String()+".0000000000"); ok {
			t.Fatal("guest's fact landed under the overlay's name")
		}
		v.waitProof("ov", *f.TxID()) // the lookup's BEEF: tx with its proven parent f
		lr, err := v.do(context.Background(), "POST", "/@ov/overlay/lookup", []byte(`{"service":"ls_guest","query":{"topic":"tm_guest"}}`), map[string]string{"content-type": "application/json"})
		if err != nil || lr.status != 200 || !has(lr.body, `"type":"output-list"`, `"outputIndex":0`) {
			t.Fatalf("lookup %s %v", lr, err)
		}
		if r := v.get("/@ov/overlay/listTopicManagers"); r.status != 200 || !has(r.body, "tm_guest", "tm_demo") {
			t.Fatalf("%s", r)
		}
	})
}

// One table of functions: a STEP of another app calls the overlay's check `admits` by its name (the
// test app guest's probe, skein-overlay test/guest/src/probe.zig: its signed typed BEEF row
// /guest/admits hands it the request's x-topics and BEEF object, as /overlay/submit hands them to
// that check) and gets the verdict the route's check gives. Before any submission: the pass the
// submission's handler then acts on ({judges, took}: tm_guest takes output 0), and nothing of the
// overlay's nor of the chain's lands from the probe's step (no admit fact, no follow, no broadcast).
// After the submission: the check's own answer, the STEAK, byte for byte the repeated submission's.
// With no topic named: the check's answer "{}", the same as /overlay/submit's.
func TestOverlayGuestCallsCheck(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.overlayGuest("ov")
		f := v.chain.Fund(2)
		v.headers(v.chain.Mine(f))
		tx := v.chain.Spend(f, 0, 900, nil)
		beef := chaintest.BEEF(t, tx)
		probe := func(topics string, body []byte) map[string]any {
			t.Helper()
			k, err := ec.NewPrivateKey()
			if err != nil {
				t.Fatal(err)
			}
			w, err := wallet.NewCompletedProtoWallet(k)
			if err != nil {
				t.Fatal(err)
			}
			hs := map[string]string{"content-type": "application/octet-stream"}
			if topics != "" {
				hs["x-topics"] = topics
			}
			rec := front.Record{Method: http.MethodPost, Path: "/guest/admits", Headers: hs, Body: body}
			if rec.Signature, err = signed.Signature(context.Background(), w, v.identity("ov"), rec.Payload()); err != nil {
				t.Fatal(err)
			}
			rw := httptest.NewRecorder()
			v.h.Front().ServeRecord(context.Background(), rw, "ov", 0, rec)
			r := reply{rw.Code, rw.Header(), rw.Body.Bytes()}
			if r.status != 200 {
				t.Fatalf("the probe: %s", r)
			}
			m, err := dagcbor.Map(r.body)
			if err != nil {
				t.Fatalf("the probe's verdict: %v %s", err, r)
			}
			return m
		}
		before := v.recorded()
		p := probe("tm_guest", beef)
		pass, ok := p["pass"].(map[string]any)
		if !ok || len(p) != 1 || fmt.Sprint(pass["judges"]) != "[tm_guest]" {
			t.Fatalf("the pass: %v", p)
		}
		took, _ := pass["took"].(map[string]any)
		tg, _ := took["tm_guest"].(map[string]any)
		if len(took) != 1 || fmt.Sprint(tg["outputsToAdmit"]) != "[0]" || fmt.Sprint(tg["coinsToRetain"]) != "[]" || fmt.Sprint(tg["previousCoins"]) != "[]" {
			t.Fatalf("the pass's took: %v", pass)
		}
		if _, ok := v.latestRecord("ov", "overlay/admit/tm_guest/"+tx.TxID().String()); ok {
			t.Fatal("the probe's call of the check landed an admit fact")
		}
		if _, ok := v.latestRecord("ov", "chain/tx/"+tx.TxID().String()); ok {
			t.Fatal("the probe's call of the check followed the transaction")
		}
		if v.recorded() != before {
			t.Fatalf("the probe's call of the check broadcast: %d", v.recorded()-before)
		}
		// The submission: the handler acts on that pass.
		r := v.submitTo("ov", "tm_guest", beef)
		if r.status != 200 || string(r.body) != `{"tm_guest":{"outputsToAdmit":[0],"coinsToRetain":[],"coinsRemoved":[]}}` {
			t.Fatalf("the STEAK: %s", r)
		}
		// Taken now: the check answers the STEAK itself, the same bytes the repeated submission gets.
		again := v.submitTo("ov", "tm_guest", beef)
		resp, ok := probe("tm_guest", beef)["response"].(map[string]any)
		if !ok || fmt.Sprint(resp["status"]) != "200" || resp["type"] != "application/json" {
			t.Fatalf("the check's own answer: %v", resp)
		}
		if body, _ := resp["body"].([]byte); !bytes.Equal(body, again.body) {
			t.Fatalf("the check's own answer %q, the repeated submission's %q", body, again.body)
		}
		// No topic named: the check's answer "{}", as /overlay/submit's.
		plain := chaintest.BEEF(t, v.chain.Spend(f, 1, 900, nil))
		none, ok := probe("", plain)["response"].(map[string]any)
		if body, _ := none["body"].([]byte); !ok || fmt.Sprint(none["status"]) != "200" || string(body) != "{}" {
			t.Fatalf("no topic named: %v", none)
		}
		if r := v.submitTo("ov", "", plain); r.status != 200 || string(r.body) != "{}" {
			t.Fatalf("no topic named, submitted: %s", r)
		}
	})
}

// OpNS (skein-opns, the app `opns`) beside the unchanged overlay app and the chain app, its topic and
// lookup registered by root as opns.topic and opns.lookup. Mainnet transactions with test headers:
// the genesis and the first mint's funding proven by test blocks; the genesis admitted (output 0);
// the first mint (935e2a47, the root to `s`) submitted unproven, its scripts (the covenant and its
// proof of work) run by the chain's check against its two proven parents, and admitted (outputs 0, 1,
// 2, the mine retained). The lookup's facts land under opns/ and /overlay/lookup answers both reads.
func TestOverlayOpNS(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.overlayOpns("opns")
		g := apptest.OpnsTx(t, "58b7558ea379f24266c7e2f5fe321992ad9a724fd7a87423ba412677179ccb25")
		f := apptest.OpnsTx(t, "0be75a1ccf2ac13375bc0fdbb0512dd2c283c9996ea74cb905fac4e6d03b8b1b")
		m := apptest.OpnsTx(t, "935e2a477bda8709874c548fda2d504d490891ccfa5f8443705a8b6a3f403fda")
		v.headers(v.chain.Mine(g), v.chain.Mine(f))
		if r := v.submitTo("opns", "tm_opns", chaintest.BEEF(t, g)); r.status != 200 || string(r.body) != `{"tm_opns":{"outputsToAdmit":[0],"coinsToRetain":[],"coinsRemoved":[]}}` {
			t.Fatalf("the genesis: %s", r)
		}
		m.Inputs[0].SourceTransaction = g
		m.Inputs[1].SourceTransaction = f
		if r := v.submitTo("opns", "tm_opns", chaintest.BEEF(t, m)); r.status != 200 || string(r.body) != `{"tm_opns":{"outputsToAdmit":[0,1,2],"coinsToRetain":[0],"coinsRemoved":[]}}` {
			t.Fatalf("the mint: %s", r)
		}
		if v.recorded() != 1 {
			t.Fatalf("the mint's broadcast: %d", v.recorded())
		}
		if rec, ok := v.latestRecord("opns", "overlay/topic/registered/tm_opns"); !ok || rec["program"] != "opns.topic" {
			t.Fatalf("the registration: %v", rec)
		}
		mid := m.TxID()
		for _, w := range []struct {
			name string
			txid []byte
			vout uint64
		}{
			{"opns/name/s", mid.CloneBytes(), 2},
			{"opns/mine/s", mid.CloneBytes(), 1},
			{"opns/mine", mid.CloneBytes(), 0},
		} {
			rec, ok := v.latestRecord("opns", w.name)
			if !ok || len(rec) != 2 || !bytes.Equal(rec["txid"].([]byte), w.txid) || fmt.Sprint(rec["vout"]) != fmt.Sprint(w.vout) {
				t.Fatalf("%s: %v %v", w.name, rec, ok)
			}
			if _, ok := v.latestRecord("opns", "overlay/"+strings.TrimPrefix(w.name, "opns/")); ok {
				t.Fatalf("%s landed under the overlay's name", w.name)
			}
		}
		v.waitProof("opns", *g.TxID()) // the lookups' BEEFs: the mint with its proven parents
		v.waitProof("opns", *f.TxID())
		for _, q := range []struct{ query, want string }{
			{`{"type":"name","name":"s"}`, `"outputIndex":2`},
			{`{"type":"mine","name":"sx"}`, `"outputIndex":1,"context":[115]`},
			{`{"type":"mine","name":"s"}`, `"outputIndex":2`},
			{`{"type":"mine","name":"b"}`, `"outputIndex":0,"context":[]`},
		} {
			lr, err := v.do(context.Background(), "POST", "/@opns/overlay/lookup", []byte(`{"service":"ls_opns","query":`+q.query+`}`), map[string]string{"content-type": "application/json"})
			if err != nil || lr.status != 200 || !has(lr.body, `"type":"output-list"`, q.want) {
				t.Fatalf("lookup %s: %s %v", q.query, lr, err)
			}
		}
		if r := v.get("/@opns/overlay/listTopicManagers"); r.status != 200 || !has(r.body, "tm_opns") {
			t.Fatalf("%s", r)
		}
	})
}

// Many requests at once (-race): reads of one instance overlapping its commits; commits of one
// instance one at a time; submissions to many instances of the fixture app txstatus, each written,
// each pinged by the follower.
func TestConcurrent(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("appa", true)
		const apps = 8
		names := make([]string, apps)
		for i := range names {
			names[i] = "ts" + string(rune('a'+i))
			v.txstatus(names[i])
		}
		txs := make([]*transaction.Transaction, 4*apps)
		f := v.chain.Fund(len(txs))
		v.headers(v.chain.Mine(f))
		for i := range txs {
			txs[i] = v.chain.Spend(f, uint32(i), 900, nil)
		}
		var wg sync.WaitGroup
		errs := make(chan string, 1000)
		stopReads := make(chan struct{})
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopReads:
						return
					default:
					}
					r, err := v.do(context.Background(), "GET", "/@appa/read", nil, nil)
					if err != nil || r.status != 200 {
						errs <- "read " + r.String()
						return
					}
				}
			}()
		}
		var cw sync.WaitGroup
		for g := 0; g < 16; g++ {
			cw.Add(1)
			go func() {
				defer cw.Done()
				if r, err := v.do(context.Background(), "POST", "/@appa/ping", nil, nil); err != nil || r.status != 200 {
					errs <- "ping " + r.String()
				}
			}()
		}
		for i, tx := range txs {
			cw.Add(1)
			go func() {
				defer cw.Done()
				r, err := v.do(context.Background(), "POST", "/@"+names[i%apps]+"/txstatus/submit", chaintest.BEEF(t, tx), nil)
				if err != nil || r.status != 200 {
					errs <- "submit " + r.String()
				}
			}()
		}
		cw.Wait()
		close(stopReads)
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Error(e)
		}
		for i, tx := range txs {
			v.wantStatus(names[i%apps], *tx.TxID(), followed)
		}
		if v.recorded() != len(txs) {
			t.Fatalf("%d broadcasts, want %d", v.recorded(), len(txs))
		}
	})
}

func TestConcurrentOverlay(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.overlay("ov")
		toks := v.tokens(6)
		var wg sync.WaitGroup
		errs := make(chan string, 100)
		for _, tok := range toks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := v.do(context.Background(), "POST", "/@ov/overlay/submit", tok, map[string]string{"x-topics": "tm_demo"})
				if err != nil || r.status != 200 || !has(r.body, `"outputsToAdmit":[0]`) {
					errs <- r.String()
				}
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				if r, err := v.do(context.Background(), "GET", "/@ov/overlay/listTopicManagers", nil, nil); err != nil || r.status != 200 {
					errs <- r.String()
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Error(e)
		}
	})
}

// WP-K10: whatever headers the front passes, the logged request record keeps only those a request
// signs (content-type, authorization, x-bsv-* but x-bsv-auth*), names lower-cased, values as given;
// the kernel drops the rest (Go's client adds User-Agent and Accept-Encoding of its own).
func TestRecordKeepsSignedHeaders(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		r, err := v.do(context.Background(), "POST", "/@app/ping", []byte("hi"), map[string]string{
			"Cookie": "a=1", "User-Agent": "k10", "X-Aggregation": "yes", "If-None-Match": `"e"`,
			"Content-Type": "text/plain; charset=x", "X-Bsv-Topic": "T",
		})
		if err != nil || r.status != 200 {
			t.Fatalf("%v %v", r, err)
		}
		var got map[string]any
		for _, p := range v.logged("app") {
			if p["path"] == "/@app/ping" {
				got = p["headers"].(map[string]any)
				break
			}
		}
		want := map[string]any{"content-type": "text/plain; charset=x", "x-bsv-topic": "T"}
		if len(got) != len(want) || got["content-type"] != want["content-type"] || got["x-bsv-topic"] != want["x-bsv-topic"] {
			t.Fatalf("the logged record's headers: %v, want %v", got, want)
		}
	})
}

// A row at the default door keeps every header the front passes, `host` with them: the name the client
// asked for, as sent, its port included.
func TestRecordKeepsHost(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.factsApp("app")
		for _, name := range []string{"Names.Example:8082", "other.example"} {
			req, err := http.NewRequest("POST", v.base+"/@app/ping", strings.NewReader("hi"))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = name
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("asked as %s: %d", name, resp.StatusCode)
			}
		}
		got := map[any]int{}
		for _, p := range v.logged("app") {
			if p["path"] == "/@app/ping" {
				got[p["headers"].(map[string]any)["host"]]++
			}
		}
		if len(got) != 2 || got["Names.Example:8082"] != 1 || got["other.example"] != 1 {
			t.Fatalf("the stored requests' hosts: %v", got)
		}
	})
}
