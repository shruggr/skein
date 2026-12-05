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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/internal/apptest"
	"github.com/shruggr/skein/gohost/internal/arctest"
	"github.com/shruggr/skein/gohost/signed"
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

// admitted: POST tx's BEEF to path (the token instance's /amm/sync or /amm/submit): answered 200,
// dag-cbor {txid, verdict: "admitted"} (the overlay's /amm/synced, /amm/submitted).
func (e *env) admitted(path string, tx *transaction.Transaction) {
	e.t.Helper()
	r := e.post(path, e.beef(tx))
	m, err := dagcbor.Map(r.body)
	if r.status != 200 || err != nil || m["txid"] != hexID(tx) || m["verdict"] != "admitted" {
		e.t.Fatalf("POST %s %s: %d %v (%v)", path, hexID(tx), r.status, m, err)
	}
}

// TestAMM: the AMM's two apps end to end on one shared-key host (BUILD-amm-e2e.md, steps 1-11).
func TestAMM(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		tokenApp := ammDist(t, "token")
		signer := apptest.App(t, signerEnv, "bin/signer.wasm")
		file, one := sharedKey(t)
		e := prepare(t, b, opts{app: func(testing.TB) string { return tokenApp }})
		imgs := t.TempDir()
		tokenImage := ammImage(t, filepath.Join(imgs, "token"), signer, tokenApp)
		e.cfg.KeyFile = file
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		ctx := context.Background()

		// The LP: a throwaway key of this test.
		lp := newKey(t)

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
		e.admitted("/@token/amm/sync", d)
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
	})
}
