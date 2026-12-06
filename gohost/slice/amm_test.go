//go:build step5

// Not built: step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet (apptest.NotPorted).
// These tests drove the app over the chain node, which is gone (plan-chain-slice-go.md G5); they come
// back, ported or removed, with the app.

package slice

// The AMM end to end on the Go host (agent-env plans/open-exchange-next/BUILD-amm-e2e.md, plan-amm-e2e.md):
// the whole host as host.Start makes it in shared-key mode (one key: the token instance's identity and the
// pool instance's are the same validator), the real kernel, the real chain node (SKEIN_CHAIN_DIR), the
// signer app (SKEIN_SIGNER_DIR) and skein-amm's two apps (SKEIN_AMM_DIR: the token app and the pool app as
// `zig build dist` lays them out), every request over the host's front, broadcast to a stand-in Arcade.
// Each image is composed here as the other slice tests compose theirs: the default config and routes, the
// signer then the AMM app installed. The pool's transactions are made by skein-amm's own builder
// (pool/txbuild) through its command cmd/ammtx, run as a child process from SKEIN_AMM_DIR: nothing of the
// contract is written here. Every other transaction is made here with go-sdk.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/arctest"
)

// The variables naming skein-amm's folder (its zig-out/dist and cmd/ammtx) and the signer app's.
const (
	ammEnv    = "SKEIN_AMM_DIR"
	signerEnv = "SKEIN_SIGNER_DIR"
)

// The two instances' handles: one token instance, one pool instance reading its facts.
const (
	ammToken = "token"
	ammPool  = "pool"
)

// The terms both instances are given (the pool's readonly fees must be these exactly: the affirm refuses
// any other). Not the vectors' 30/5/10, so the fees are the builder's parameters indeed.
var ammTerms = map[string]any{"lpFeeBps": uint64(25), "validatorFeeBps": uint64(7), "commissionBps": uint64(12)}

// ammDist: the folder `zig build dist` lays app (token | pool) out in, under SKEIN_AMM_DIR (unset: the
// test is skipped; set, the folder missing: failed).
func ammDist(t testing.TB, app string) string {
	t.Helper()
	dir := os.Getenv(ammEnv)
	if dir == "" {
		t.Skipf("%s is not set: set it to a skein-amm folder (zig build dist run) to run this test", ammEnv)
	}
	d := filepath.Join(dir, "zig-out", "dist", app, "amm")
	if _, err := os.Stat(filepath.Join(d, "etc", "app.json")); err != nil {
		t.Fatalf("%s=%s: no %s app at %s (run `zig build dist` there): %v", ammEnv, dir, app, d, err)
	}
	return d
}

// ammImage: a folder holding images/default's etc/ and an etc/apps.json installing the signer app then
// app (absolute paths), as skein-amm's image/token and image/pool name them.
func ammImage(t testing.TB, dir, signer, app string) string {
	t.Helper()
	image(t, dir, app)
	b := fmt.Sprintf(`{"install": [%q, %q]}`, signer, app)
	if err := os.WriteFile(filepath.Join(dir, "etc", "apps.json"), []byte(b), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// signedBy: a signed POST from w (dag-cbor body) to h through the front.
func (e *env) signedBy(w *wallet.CompletedProtoWallet, h, path string, body map[string]any) reply {
	e.t.Helper()
	b := dagcbor.MustEncode(body)
	hs := map[string]string{"content-type": "application/cbor"}
	rec := front.Record{Method: http.MethodPost, Path: path, Headers: hs, Body: b}
	sig, err := signed.Signature(context.Background(), w, e.identity(h), rec.Payload())
	if err != nil {
		e.t.Fatal(err)
	}
	rec.Signature = sig
	rw := httptest.NewRecorder()
	e.h.Front().ServeRecord(context.Background(), rw, h, 0, rec)
	return reply{status: rw.Code, typ: rw.Header().Get("Content-Type"), body: rw.Body.Bytes()}
}

// ammtx: skein-amm's cmd/ammtx built from SKEIN_AMM_DIR (unset: the test is skipped), run once per
// request: one JSON request on stdin, its answer on stdout, from SKEIN_AMM_DIR (the contract is read
// there, pool/Pool.runar.go).
type ammtx struct {
	bin, dir string
}

func buildAmmtx(t testing.TB) *ammtx {
	t.Helper()
	dir := os.Getenv(ammEnv)
	if dir == "" {
		t.Skipf("%s is not set: set it to a skein-amm folder (zig build dist run) to run this test", ammEnv)
	}
	x := &ammtx{bin: filepath.Join(t.TempDir(), "ammtx"), dir: dir}
	build := exec.Command("go", "-C", dir, "build", "-o", x.bin, "./cmd/ammtx")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%s=%s: go build ./cmd/ammtx: %v\n%s", ammEnv, dir, err, out)
	}
	return x
}

// run: the answer to req (the test fails on the command's error).
func (x *ammtx) run(t testing.TB, req map[string]any) map[string]any {
	t.Helper()
	in, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(x.bin)
	c.Dir = x.dir
	c.Stdin = bytes.NewReader(in)
	var out, errOut bytes.Buffer
	c.Stdout, c.Stderr = &out, &errOut
	runErr := c.Run()
	var ans map[string]any
	if err := json.Unmarshal(out.Bytes(), &ans); err != nil || runErr != nil {
		t.Fatalf("ammtx %v: %v %s %s", req["op"], runErr, out.Bytes(), errOut.Bytes())
	}
	return ans
}

// hexOf: the bytes of a hex field of an answer.
func hexOf(t testing.TB, m map[string]any, k string) []byte {
	t.Helper()
	s, ok := m[k].(string)
	b, err := hex.DecodeString(s)
	if !ok || err != nil {
		t.Fatalf("%s: not hex (%v)", k, m[k])
	}
	return b
}

// djBytes: a dag-json bytes value ({"/": {"bytes": <base64>}}).
func djBytes(t testing.TB, v any) []byte {
	t.Helper()
	m, _ := v.(map[string]any)
	in, _ := m["/"].(map[string]any)
	s, ok := in["bytes"].(string)
	b, err := base64.RawStdEncoding.DecodeString(s)
	if !ok || err != nil {
		t.Fatalf("not dag-json bytes: %v", v)
	}
	return b
}

// anyoneKey: BRC-42's `anyone` counterparty (the scalar 1).
func anyoneKey() *ec.PrivateKey {
	k, _ := ec.PrivateKeyFromBytes(append(make([]byte, 31), 1))
	return k
}

// validatorKey: the validator key a pool names for key ID id: the identity's BRC-42 child with the
// anyone counterparty under `1-amm pool-<id>` (skein-amm src/pool.zig validator_protocol), derived
// from public keys alone.
func validatorKey(t testing.TB, identity *ec.PublicKey, id string) []byte {
	t.Helper()
	k, err := identity.DeriveChild(anyoneKey(), "1-amm pool-"+id)
	if err != nil {
		t.Fatal(err)
	}
	return k.Compressed()
}

// p2pkhIn: an input spending src:vout, a p2pkh output to k.
func p2pkhIn(t testing.TB, src *transaction.Transaction, vout uint32, k *ec.PrivateKey) *transaction.TransactionInput {
	t.Helper()
	u, err := p2pkh.Unlock(k, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &transaction.TransactionInput{SourceTXID: src.TxID(), SourceTxOutIndex: vout, SourceTransaction: src, UnlockingScriptTemplate: u, SequenceNumber: 0xffffffff}
}

// ammFund: a funding transaction paying each amount to the p2pkh of its key (its own input a made-up
// prevout, as chaintest's Fund: proven by its block), mined in a block of its own.
func (e *env) ammFund(pays ...ammPay) *transaction.Transaction {
	e.t.Helper()
	f := e.c.Fund(0)
	for _, p := range pays {
		f.AddOutput(&transaction.TransactionOutput{Satoshis: p.sats, LockingScript: p2pkhOf(e.t, p.key)})
	}
	e.minedAlone(f)
	return f
}

type ammPay struct {
	sats uint64
	key  *ec.PrivateKey
}

func p2pkhOf(t testing.TB, k *ec.PrivateKey) *script.Script {
	t.Helper()
	s, err := p2pkh.Lock(must(script.NewAddressFromPublicKey(k.PubKey(), false)))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newKey(t testing.TB) *ec.PrivateKey {
	t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// ammRecord: the latest fact name of h, its record (the test fails when there is none).
func (e *env) ammRecord(h, name string) map[string]any {
	e.t.Helper()
	r := e.fact(h, name)
	if r == nil {
		e.t.Fatalf("%s: no fact %s", h, name)
	}
	return r.record
}

// sameTerms: rec holds ammTerms' three fees.
func sameTerms(t testing.TB, what string, rec any) {
	t.Helper()
	m, _ := rec.(map[string]any)
	for k, v := range ammTerms {
		if colorNum(m[k]) != v.(uint64) {
			t.Fatalf("%s: %s is %v, want %v (%v)", what, k, m[k], v, m)
		}
	}
}

// synced: POST tx's BEEF to the token instance's /amm/sync: answered 200, dag-cbor {txid, verdict:
// "admitted"} (the overlay's /amm/synced).
func (e *env) synced(tx *transaction.Transaction) {
	e.t.Helper()
	r := e.post("/@"+ammToken+"/amm/sync", e.beef(tx))
	m, err := dagcbor.Map(r.body)
	if r.status != 200 || err != nil || m["txid"] != hexID(tx) || m["verdict"] != "admitted" {
		e.t.Fatalf("POST /amm/sync %s: %s (%v)", hexID(tx), r, err)
	}
}

// ammSubmit: POST tx's BEEF to the token instance's /amm/submit: answered the topic's STEAK.
func (e *env) ammSubmit(tx *transaction.Transaction, topic, admit, retain string) {
	e.t.Helper()
	r := e.post("/@"+ammToken+"/amm/submit", e.beef(tx))
	if r.status != 200 {
		e.t.Fatalf("POST /amm/submit %s: %s", hexID(tx), r)
	}
	sameJSON(e.t, r.body, colorSteak(topic, admit, retain))
}

// poolRead: GET the pool instance's /amm/validator/pool: 200, dag-cbor {pool, terms?}.
func (e *env) poolRead() map[string]any {
	e.t.Helper()
	r := e.get("/@" + ammPool + "/amm/validator/pool")
	m, err := dagcbor.Map(r.body)
	if r.status != 200 || err != nil {
		e.t.Fatalf("GET /amm/validator/pool: %s (%v)", r, err)
	}
	return m
}

func asBytes(v any) []byte { b, _ := v.([]byte); return b }

// ammSwapper: what the test's swaps share: the builder, the pool's params, the taker and the relay.
type ammSwapper struct {
	e      *env
	x      *ammtx
	params map[string]any
	taker  *ec.PrivateKey
	relay  *ec.PrivateKey
}

// build: a Swap of the pool output src:vout (an unsigned one, as a taker sends it: the validator's slot
// OP_0, the taker's inputs signed) of amountIn (bsvIn: sats) from the taker's inputs ins (each its
// source and vout), tokenChange back to the taker; the payout, token change and sats change to the
// taker, the commission to the relay, 500 sat to the miner. Its sources attached (the funding's BEEF is
// the swap's own: the sources back to proven ones).
func (w *ammSwapper) build(src *transaction.Transaction, vout uint32, amountIn int64, bsvIn bool, tokenChange int64, ins ...ammIn) (*transaction.Transaction, map[string]any) {
	t := w.e.t
	t.Helper()
	var inputs []any
	known := map[string]*transaction.Transaction{hexID(src): src}
	for _, i := range ins {
		inputs = append(inputs, map[string]any{"tx": hex.EncodeToString(i.src.Bytes()), "vout": i.vout, "key": hex.EncodeToString(w.taker.Serialize())})
		known[hexID(i.src)] = i.src
	}
	th := hex.EncodeToString(w.taker.PubKey().Hash())
	ans := w.x.run(t, map[string]any{"op": "swap", "params": w.params, "source": map[string]any{"tx": hex.EncodeToString(src.Bytes()), "vout": vout},
		"amountIn": amountIn, "bsvIn": bsvIn, "userPkh": th, "commissionPkh": hex.EncodeToString(w.relay.PubKey().Hash()),
		"tokenChangePkh": th, "tokenChange": tokenChange, "changePkh": th, "fee": 500, "inputs": inputs})
	tx, err := transaction.NewTransactionFromBytes(hexOf(t, ans, "tx"))
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range tx.Inputs {
		in.SourceTransaction = known[in.SourceTXID.String()]
		if in.SourceTransaction == nil {
			t.Fatalf("the swap's input %s: no source", in.SourceTXID)
		}
	}
	return tx, ans
}

type ammIn struct {
	src  *transaction.Transaction
	vout uint32
}

// ask: POST the swap request {funding: <the swap's BEEF>, swap: <its raw bytes>, pool: "<txid>_<vout>"}
// (dag-cbor) to the pool instance's /amm/validator/swap.
func (w *ammSwapper) ask(swap *transaction.Transaction) reply {
	t := w.e.t
	t.Helper()
	in := swap.Inputs[0]
	body := dagcbor.MustEncode(map[string]any{"funding": w.e.beef(swap), "swap": swap.Bytes(), "pool": fmt.Sprintf("%s_%d", in.SourceTXID, in.SourceTxOutIndex)})
	r, err := w.e.do(context.Background(), "POST", "/@"+ammPool+"/amm/validator/swap", "application/cbor", body)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// signedSwap: the answer of a swap the validator signed, {ok: true, tx, txid, beef}: the signed
// transaction (its sources the unsigned one's), the pool input verified by go-sdk's interpreter (the
// builder's verify), and the answer's BEEF.
func (w *ammSwapper) signedSwap(r reply, unsigned *transaction.Transaction) (*transaction.Transaction, []byte) {
	t := w.e.t
	t.Helper()
	m, err := dagcbor.Map(r.body)
	if r.status != 200 || err != nil || m["ok"] != true {
		t.Fatalf("the swap: %s (%v)", r, err)
	}
	tx, err := transaction.NewTransactionFromBytes(asBytes(m["tx"]))
	if err != nil || m["txid"] != hexID(tx) {
		t.Fatalf("the answer's tx and txid: %v %v", m["txid"], err)
	}
	if len(tx.Inputs) != len(unsigned.Inputs) {
		t.Fatal("the signed swap is not the swap asked")
	}
	var sources []any
	for i, in := range tx.Inputs {
		u := unsigned.Inputs[i]
		if !in.SourceTXID.IsEqual(u.SourceTXID) || in.SourceTxOutIndex != u.SourceTxOutIndex {
			t.Fatal("the signed swap spends other outputs than the swap asked")
		}
		in.SourceTransaction = u.SourceTransaction
		sources = append(sources, hex.EncodeToString(u.SourceTransaction.Bytes()))
	}
	if !bytes.Equal(tx.Outputs[0].LockingScript.Bytes(), unsigned.Outputs[0].LockingScript.Bytes()) {
		t.Fatal("the signed swap's continuation is not the swap asked")
	}
	w.x.run(t, map[string]any{"op": "verify", "tx": hex.EncodeToString(tx.Bytes()), "sources": sources, "input": 0})
	beef, _ := m["beef"].([]byte)
	if len(beef) == 0 {
		t.Fatal("the answer carries no BEEF")
	}
	return tx, beef
}

// swapID: the swap's id (skein-amm messages.zig swapId): the first 16 bytes of
// sha256("amm-swap-relay" ‖ sha256(swap)), as 32 hex digits.
func swapID(swap []byte) string {
	in := sha256.Sum256(swap)
	out := sha256.Sum256(append([]byte("amm-swap-relay"), in[:]...))
	return hex.EncodeToString(out[:16])
}

// relay: the relay's part (BUILD-amm-e2e step 5): the signed swap's BEEF as the validator answered it,
// POSTed to the token instance's /amm/submit: answered the topic's STEAK.
func (e *env) relay(beef []byte, topic, admit, retain string) {
	e.t.Helper()
	r := e.post("/@"+ammToken+"/amm/submit", beef)
	if r.status != 200 {
		e.t.Fatalf("the relay's POST /amm/submit: %s", r)
	}
	sameJSON(e.t, r.body, colorSteak(topic, admit, retain))
}

// TestAMM: the AMM's two apps end to end on one shared-key host (BUILD-amm-e2e.md, steps 1-11).
func TestAMM(t *testing.T) {
	tx := buildAmmtx(t)
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		x := tx
		tokenApp := ammDist(t, "token")
		signer := apptest.App(t, signerEnv, "bin/signer.wasm")
		file, one := sharedKey(t)
		e := prepare(t, b, opts{app: func(testing.TB) string { return tokenApp }})
		imgs := t.TempDir()
		tokenImage := ammImage(t, filepath.Join(imgs, "token"), signer, tokenApp)
		poolImage := ammImage(t, filepath.Join(imgs, "pool"), signer, ammDist(t, "pool"))
		e.cfg.KeyFile = file
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		ctx := context.Background()

		// The parties, throwaway keys of this test: the LP (its two fee keys apart), the taker.
		lp, lpSatsFee, lpTokenFee, taker := newKey(t), newKey(t), newKey(t), newKey(t)
		lpW, err := wallet.NewCompletedProtoWallet(lp)
		if err != nil {
			t.Fatal(err)
		}

		// 1. The token: a 1Color deploy of 10,000,000 to the LP, mined; the token instance made, claimed
		// by root, its topic and both lookups registered; the deploy delivered to /amm/sync.
		f := e.fund(1)
		d := e.colorTx(f, 0, nil, colorOut{10_000_000, p2pkhOf(t, lp)})
		e.minedAlone(d)
		asset := hexID(d) + "_0"
		topic := "tm_color_" + asset
		if _, err := e.h.Maker().Create(ctx, ammToken, tokenImage); err != nil {
			t.Fatalf("the token instance (the signer and the token app): %v", err)
		}
		if id := e.identity(ammToken); string(id) != string(one.PubKey().Compressed()) {
			t.Fatal("the token instance's identity is not the shared key")
		}
		regs := []apptest.Registration{
			{Path: "/amm/register", Body: map[string]any{"topic": topic, "program": "color-topic"}},
			{Path: "/amm/registerLookup", Body: map[string]any{"service": "ls_color_" + asset, "program": "color-lookup", "topics": []any{topic}}},
			{Path: "/amm/registerLookup", Body: map[string]any{"service": "ls_amm_" + asset, "program": "amm-lookup", "topics": []any{topic}}},
		}
		if err := apptest.SetUp(ctx, e.root, e.identity(ammToken), serveTo(e.h, ammToken), regs); err != nil {
			t.Fatal(err)
		}
		e.synced(d)
		if r := e.get("/@token/amm/token"); r.status != 200 || !has(r.body, `"tokenId":"`+asset+`"`) || !has(r.body, `"topic":"`+topic+`"`) {
			t.Fatalf("GET /amm/token: %s", r)
		}

		// 2. Root's terms on the token instance: the fact amm/terms, and the AMM lookup's state body
		// raised again carrying them.
		if r := e.signedTo(ammToken, "/amm/validator", map[string]any{"fn": "terms", "args": ammTerms}); r.status != 200 {
			t.Fatalf("/amm/validator terms: %s", r)
		}
		sameTerms(t, "amm/terms", e.ammRecord(ammToken, "amm/terms"))
		body, _ := e.ammRecord(ammToken, "amm/lookup/state/ls_amm_"+asset)["body"].([]byte)
		st, err := dagcbor.Map(body)
		if err != nil {
			t.Fatalf("the ls_amm state body: %v", err)
		}
		sameTerms(t, "the ls_amm state body's terms", st["terms"])

		// 3. The pool deploy (skein-amm 0.13.0): the LP proposes the pool (its validator key, nonce and
		// affirmation not yet known) and asks the token instance to affirm it (/amm/call, signed by the
		// LP: role user); the deploy built with the answer — 0 the pool, 1 50,000 tokens to the taker, 2
		// the LP's token change, 3 its sats change — and submitted to the token instance.
		const poolSats, poolTokens, deployFee = 1_000_000, 5_000_000, 500
		lpFund := e.ammFund(ammPay{poolSats + 1_000_000, lp})
		params := map[string]any{"assetId": hex.EncodeToString(d.TxID().CloneBytes()), "lpFeeBps": ammTerms["lpFeeBps"],
			"validatorFeeBps": ammTerms["validatorFeeBps"], "commissionBps": ammTerms["commissionBps"]}
		state := map[string]any{"bsv": poolSats, "tokens": poolTokens, "lpPubKey": hex.EncodeToString(lp.PubKey().Compressed()),
			"validatorPubKey": hex.EncodeToString(make([]byte, 33)), "identity": hex.EncodeToString(one.PubKey().Compressed()),
			"nonce": hex.EncodeToString(make([]byte, 32)), "lpSatsPkh": hex.EncodeToString(lpSatsFee.PubKey().Hash()),
			"lpTokenPkh": hex.EncodeToString(lpTokenFee.PubKey().Hash()), "affirmation": ""}
		proposed := hexOf(t, x.run(t, map[string]any{"op": "pool", "params": params, "pool": state}), "script")
		r := e.signedBy(lpW, ammToken, "/amm/call", map[string]any{"fn": "amm.pool.affirm", "args": map[string]any{"pool": proposed, "satoshis": uint64(poolSats)}})
		var aff struct {
			Fn     string         `json:"fn"`
			Result map[string]any `json:"result"`
		}
		if r.status != 200 || json.Unmarshal(r.body, &aff) != nil || aff.Fn != "amm.pool.affirm" || aff.Result == nil {
			t.Fatalf("/amm/call amm.pool.affirm: %s", r)
		}
		vpk, nonce, affirmation := djBytes(t, aff.Result["validatorPubKey"]), djBytes(t, aff.Result["nonce"]), djBytes(t, aff.Result["signature"])
		if !bytes.Equal(vpk, validatorKey(t, one.PubKey(), hex.EncodeToString(nonce))) {
			t.Fatal("the affirmed validatorPubKey is not the identity's child keyed by the nonce")
		}
		state["validatorPubKey"], state["nonce"], state["affirmation"] = hex.EncodeToString(vpk), hex.EncodeToString(nonce), hex.EncodeToString(affirmation)
		poolLock := hexOf(t, x.run(t, map[string]any{"op": "pool", "params": params, "pool": state}), "script")
		id := d.TxID().CloneBytes()
		deploy := transaction.NewTransaction()
		deploy.AddInput(p2pkhIn(t, d, 0, lp))
		deploy.AddInput(p2pkhIn(t, lpFund, 0, lp))
		deploy.AddOutput(&transaction.TransactionOutput{Satoshis: poolSats, LockingScript: script.NewFromBytes(poolLock)})
		deploy.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: colorLock(t, id, 50_000, p2pkhOf(t, taker))})
		deploy.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: colorLock(t, id, 10_000_000-poolTokens-50_000, p2pkhOf(t, lp))})
		deploy.AddOutput(&transaction.TransactionOutput{Satoshis: 1 + poolSats + 1_000_000 - poolSats - 2 - deployFee, LockingScript: p2pkhOf(t, lp)})
		if err := deploy.Sign(); err != nil {
			t.Fatal(err)
		}
		e.ammSubmit(deploy, topic, "[0,1,2]", "[0]")
		judged := e.ammRecord(ammToken, "amm/judged/"+topic+"/"+hexID(deploy))
		if judged["verdict"] != "applied" || fmt.Sprint(judged["outputsToAdmit"]) != "[0 1 2]" {
			t.Fatalf("the deploy's judgement: %v", judged)
		}
		hop := e.ammRecord(ammToken, "amm/output/"+hexID(deploy)+".0")
		if hop["type"] != "deploy" || hop["validatorIdentityKey"] != hex.EncodeToString(one.PubKey().Compressed()) || hop["keyId"] != hex.EncodeToString(nonce) {
			t.Fatalf("the deploy's hop row: %v", hop)
		}

		// 4. The pool instance: made from the pool image wired to read the token instance's facts, claimed,
		// root's terms on it; the deploy's BEEF to /amm/pool/deploy. The node's word on the deploy makes
		// it the pool: the facts deploy, current and the watch on the pool output; a second deploy is
		// refused; /amm/validator/pool answers the live pool and the terms.
		if _, err := e.h.CreateReading(ctx, ammPool, poolImage, ammToken); err != nil {
			t.Fatalf("the pool instance (the signer and the pool app): %v", err)
		}
		if f, ok, err := e.h.FactsOf(ammPool); err != nil || !ok || f != ammToken {
			t.Fatalf("the pool instance's facts wiring: %q %v %v", f, ok, err)
		}
		if err := apptest.SetUp(ctx, e.root, e.identity(ammPool), serveTo(e.h, ammPool), nil); err != nil {
			t.Fatal(err)
		}
		if r := e.signedTo(ammPool, "/amm/validator", map[string]any{"fn": "terms", "args": ammTerms}); r.status != 200 {
			t.Fatalf("the pool's /amm/validator terms: %s", r)
		}
		sameTerms(t, "the pool's amm/terms", e.ammRecord(ammPool, "amm/terms"))
		deployOp := hexID(deploy) + "_0"
		if r := e.post("/@pool/amm/pool/deploy", e.beef(deploy)); r.status != 200 {
			t.Fatalf("POST /amm/pool/deploy: %s", r)
		}
		eventually(t, time.Minute, "the pool's current output", func() bool {
			r := e.fact(ammPool, "amm/pool/current")
			return r != nil && r.record["outpoint"] == deployOp
		})
		if r := e.ammRecord(ammPool, "amm/pool/deploy"); r["outpoint"] != deployOp {
			t.Fatalf("amm/pool/deploy: %v", r)
		}
		e.ammRecord(ammPool, "amm/watching/output/"+hexID(deploy)+".0/chain")
		e.ammRecord(ammPool, "amm/pool/tx/"+hexID(deploy))
		if r := e.post("/@pool/amm/pool/deploy", e.beef(deploy)); r.status != 409 || !has(r.body, "ERR_HAS_POOL") {
			t.Fatalf("a second deploy: %s", r)
		}
		live := e.poolRead()
		lp0, _ := live["pool"].(map[string]any)
		if lp0["outpoint"] != deployOp || colorNum(lp0["bsvReserve"]) != poolSats || colorNum(lp0["tokenReserve"]) != poolTokens ||
			!bytes.Equal(asBytes(lp0["validatorPubKey"]), vpk) || !bytes.Equal(asBytes(lp0["validatorIdentity"]), one.PubKey().Compressed()) {
			t.Fatalf("/amm/validator/pool: %v", live)
		}
		sameTerms(t, "/amm/validator/pool's terms", live["terms"])

		// 5. Swap 1: 20,000 sats in for tokens, sent unsigned to the pool instance; signed (the pool
		// input verifies); the pool's facts move to the continuation; the host submits it to the node
		// and broadcasts it (taken); the relay's part: the signed swap's BEEF to the token instance.
		w := &ammSwapper{e: e, x: x, params: params, taker: taker, relay: newKey(t)}
		takerFund := e.ammFund(ammPay{500_000, taker}, ammPay{100_000, taker}, ammPay{100_000, taker}, ammPay{100_000, taker})
		u1, q1 := w.build(deploy, 0, 20_000, true, 0, ammIn{takerFund, 0})
		r1 := w.ask(u1)
		swap1, beef1 := w.signedSwap(r1, u1)
		sw1 := hexID(swap1)
		if r := e.ammRecord(ammPool, "amm/pool/current"); r["outpoint"] != sw1+"_0" {
			t.Fatalf("amm/pool/current after swap 1: %v", r)
		}
		if r := e.ammRecord(ammPool, "amm/pool/tx/"+sw1); r["pool"] != deployOp || r["swap"] != swapID(u1.Bytes()) {
			t.Fatalf("amm/pool/tx/<swap 1>: %v", r)
		}
		if r := e.ammRecord(ammPool, "amm/pool/output/"+hexID(deploy)+".0"); r["state"] != "spent" || r["spentBy"] != sw1 {
			t.Fatalf("the deploy's pool output: %v", r)
		}
		if r := e.ammRecord(ammPool, "amm/submitting/"+sw1+"/pool/submit"); !bytes.Equal(asBytes(r["beef"]), beef1) {
			t.Fatalf("the submit fact of swap 1: %v", r)
		}
		e.ammRecord(ammPool, "amm/watching/output/"+sw1+".0/chain")
		if r := e.ammRecord(ammPool, "amm/swap/"+swapID(u1.Bytes())); !bytes.Equal(asBytes(r["answer"]), r1.body) {
			t.Fatalf("amm/swap/<id> of swap 1: %v", r)
		}
		eventually(t, time.Minute, "the node holds swap 1", func() bool { s, _ := e.status(swap1); return s != "" })
		wctx, cancel := context.WithTimeout(ctx, time.Minute)
		taken, err := svc.WaitTaken(wctx, sw1)
		cancel()
		if err != nil || !taken.Taken {
			t.Fatalf("swap 1's broadcast: %+v %v", taken, err)
		}
		e.relay(beef1, topic, "[0,1]", "[0]")
		if hop := e.ammRecord(ammToken, "amm/output/"+sw1+".0"); hop["type"] != "swap" || hop["keyId"] != deployOp {
			t.Fatalf("swap 1's hop row: %v", hop)
		}
		next1, _ := q1["next"].(map[string]any)
		if live := e.poolRead(); !has([]byte(fmt.Sprint(live["pool"])), "outpoint:"+sw1+"_0") || colorNum(live["pool"].(map[string]any)["tokenReserve"]) != uint64(next1["tokens"].(float64)) {
			t.Fatalf("/amm/validator/pool after swap 1: %v (the builder's next %v)", live, next1)
		}

		// 6. Swap 2 on swap 1's continuation: the taker's 50,000 tokens (the deploy's output 1) in for
		// sats; signed, relayed, admitted (the token fees' outputs with the continuation).
		u2, _ := w.build(swap1, 0, 50_000, false, 0, ammIn{deploy, 1}, ammIn{takerFund, 1})
		swap2, beef2 := w.signedSwap(w.ask(u2), u2)
		sw2 := hexID(swap2)
		if r := e.ammRecord(ammPool, "amm/pool/current"); r["outpoint"] != sw2+"_0" {
			t.Fatalf("amm/pool/current after swap 2: %v", r)
		}
		e.relay(beef2, topic, "[0,2,3,4]", "[0,1]")
		if hop := e.ammRecord(ammToken, "amm/output/"+sw2+".0"); hop["type"] != "swap" || hop["keyId"] != sw1+"_0" {
			t.Fatalf("swap 2's hop row: %v", hop)
		}

		// 7. Swap 1's request again: its outcome answered, byte for byte; nothing stated again.
		if r := w.ask(u1); r.status != 200 || !bytes.Equal(r.body, r1.body) {
			t.Fatalf("swap 1 again: %s, want %s", r, r1)
		}
		for _, name := range []string{"amm/pool/tx/" + sw1, "amm/submitting/" + sw1 + "/pool/submit", "amm/swap/" + swapID(u1.Bytes())} {
			if n := len(e.events(ammPool, name)); n != 1 {
				t.Fatalf("%s: %d facts after the resend, want 1", name, n)
			}
		}

		// 8. A swap naming the deploy's pool output, spent: passed by the check as stale, answered by the
		// step 200 {ok: false, reason: pool_spent} with the newest pool (swap 2's continuation); its outcome
		// stated (every step states its answer, pool_app.zig emitOutcome), the pool as it was.
		u8, _ := w.build(deploy, 0, 10_000, true, 0, ammIn{takerFund, 2})
		r8 := w.ask(u8)
		m8, err := dagcbor.Map(r8.body)
		if r8.status != 200 || err != nil || m8["ok"] != false || m8["reason"] != "pool_spent" {
			t.Fatalf("the stale swap: %s (%v)", r8, err)
		}
		if p8, _ := m8["pool"].(map[string]any); p8["outpoint"] != sw2+"_0" {
			t.Fatalf("the stale swap's newest pool: %v", m8["pool"])
		}
		if r := e.ammRecord(ammPool, "amm/swap/"+swapID(u8.Bytes())); !bytes.Equal(asBytes(r["answer"]), r8.body) {
			t.Fatal("the stale swap's outcome is not its answer")
		}

		// 9. A tokens-in swap on the current pool output whose token input is a transfer the topic never
		// saw (the LP's token change moved to the taker, not submitted): refused 400 topic_refused by the
		// check (no step: nothing stated); the pool as it was.
		moved := transaction.NewTransaction()
		moved.AddInput(p2pkhIn(t, deploy, 2, lp))
		moved.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: colorLock(t, id, 10_000_000-poolTokens-50_000, p2pkhOf(t, taker))})
		if err := moved.Sign(); err != nil {
			t.Fatal(err)
		}
		u9, _ := w.build(swap2, 0, 40_000, false, 10_000_000-poolTokens-50_000-40_000, ammIn{moved, 0}, ammIn{takerFund, 3})
		if r := w.ask(u9); r.status != 400 || !has(r.body, "topic_refused") {
			t.Fatalf("the swap with an unseen token input: %s", r)
		}
		if r := e.ammRecord(ammPool, "amm/pool/current"); r["outpoint"] != sw2+"_0" {
			t.Fatalf("amm/pool/current after the refused swaps: %v", r)
		}
		if r := e.fact(ammPool, "amm/swap/"+swapID(u9.Bytes())); r != nil {
			t.Fatal("the check's refusal reached the step: its outcome was stated")
		}

		// 10. The LP's Close of the current pool output (skein-amm's builder; the LP's signature), its
		// sats to one key of the LP's, every token to another, submitted to the token instance. The node
		// tells the pool instance's watch: the pool is closed; /amm/validator/pool says so.
		lpOut := newKey(t)
		cl := x.run(t, map[string]any{"op": "close", "params": params, "source": map[string]any{"tx": hex.EncodeToString(swap2.Bytes()), "vout": 0},
			"lpKey": hex.EncodeToString(lp.Serialize()), "satsPkh": hex.EncodeToString(lpOut.PubKey().Hash()),
			"tokenPkh": hex.EncodeToString(lpTokenFee.PubKey().Hash()), "fee": 600})
		closeTx, err := transaction.NewTransactionFromBytes(hexOf(t, cl, "tx"))
		if err != nil {
			t.Fatal(err)
		}
		closeTx.Inputs[0].SourceTransaction = swap2
		e.ammSubmit(closeTx, topic, "[1]", "[0]")
		eventually(t, time.Minute, "the pool closed", func() bool {
			r := e.fact(ammPool, "amm/pool/current")
			return r != nil && r.record["closed"] == true
		})
		if r := e.ammRecord(ammPool, "amm/pool/current"); r["last"] != sw2+"_0" || r["by"] != hexID(closeTx) {
			t.Fatalf("amm/pool/current after the Close: %v", r)
		}
		if p, _ := e.poolRead()["pool"].(map[string]any); p["closed"] != true || p["outpoint"] != sw2+"_0" || p["closedBy"] != hexID(closeTx) {
			t.Fatalf("/amm/validator/pool after the Close: %v", p)
		}
		if hop := e.ammRecord(ammToken, "amm/output/"+sw2+".0"); hop["type"] != "swap" {
			t.Fatalf("swap 2's hop row after the Close: %v", hop)
		}

		// 11. A restart: the host stopped and started again on its home (a new broadcaster); the pool's
		// reads and both swaps' outcomes answer byte for byte as before.
		reads := []string{"/@pool/amm/validator/pool", "/@pool/amm/validator/outcome?swap=" + swapID(u1.Bytes()),
			"/@pool/amm/validator/outcome?swap=" + swapID(u2.Bytes()), "/@token/amm/token"}
		before := map[string]reply{}
		for _, path := range reads {
			if before[path] = e.get(path); before[path].status != 200 {
				t.Fatalf("GET %s: %s", path, before[path])
			}
		}
		svc.Close()
		e.stop()
		svc = e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		for _, path := range reads {
			if r := e.get(path); r.status != 200 || r.typ != before[path].typ || !bytes.Equal(r.body, before[path].body) {
				t.Fatalf("GET %s after the restart: %s, before %s", path, r, before[path])
			}
		}
		if f, ok, err := e.h.FactsOf(ammPool); err != nil || !ok || f != ammToken {
			t.Fatalf("the pool instance's facts wiring after the restart: %q %v %v", f, ok, err)
		}
	})
}
