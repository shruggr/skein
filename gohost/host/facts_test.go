package host

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

// wire: the host's facts record of p written as CreateReading writes it (p reads t's facts).
func (v *env) wire(p, t string) {
	v.t.Helper()
	if err := v.h.Store().PutRecords(store.KV{Key: FactsKey(p), Value: dagcbor.MustEncode(map[string]any{"instance": t})}); err != nil {
		v.t.Fatal(err)
	}
}

// factsRead: GET /@p/facts (the read row whose handler is next.wasm's factsevents): {rows} or {error}.
func (v *env) factsRead(p string) map[string]any {
	v.t.Helper()
	r := v.get("/@" + p + "/facts")
	if r.status != 200 {
		v.t.Fatalf("/@%s/facts: %s", p, r)
	}
	m, err := dagcbor.Map(r.body)
	if err != nil {
		v.t.Fatalf("/@%s/facts: %v (%x)", p, err, r.body)
	}
	return m
}

// eventsOf: the `events` of t for q, as the kernel answers them on a view of t.
func (v *env) eventsOf(t string, q map[string]any) []byte {
	v.t.Helper()
	var out []byte
	err := v.h.Pool().View(context.Background(), t, func(c *pool.Call) error {
		r, err := c.Op("events", q)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return errors.New(r.Error)
		}
		out = r.OK
		return nil
	})
	if err != nil {
		v.t.Fatal(err)
	}
	return out
}

func rowsOf(t testing.TB, m map[string]any) []any {
	t.Helper()
	rows, ok := m["rows"].([]any)
	if !ok {
		t.Fatalf("no rows: %v", m)
	}
	return rows
}

func wantFactsError(t testing.TB, m map[string]any, parts ...string) {
	t.Helper()
	e, _ := m["error"].(string)
	if e == "" || !has([]byte(e), parts...) {
		t.Fatalf("want an error with %q, got %v", parts, m)
	}
}

// S1-b: the facts service. An instance p that holds the `facts` service reads, from a read row and a
// check, the facts of the instance the host wired to it (its own record, FactsKey) — the kernel's
// `events` on a view of that instance, rows as they are. Refused: nothing wired; the wired instance
// stopped (read again once started); it has no state; the app holds no facts service.
func TestFactsService(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("t", true)
		v.appGranted("p", []any{"chain", "facts"})
		v.wire("p", "t")
		latest := map[string]any{"name": "next/ping", "latest": true}

		// Nothing emitted yet: no rows (and the check refuses on none).
		if rows := rowsOf(t, v.factsRead("p")); len(rows) != 0 {
			t.Fatalf("rows before any fact: %v", rows)
		}
		if r := v.post("/@p/keep", nil); r.status != 418 || !has(r.body, "rows 0 -") {
			t.Fatalf("keep before any fact: %s", r)
		}

		// t states next/ping: p's read answers t's own events, byte for byte.
		if r := v.post("/@t/ping", nil); r.status != 200 {
			t.Fatal(r)
		}
		m := v.factsRead("p")
		rows := rowsOf(t, m)
		if len(rows) != 1 {
			t.Fatalf("rows: %v", rows)
		}
		if row, _ := rows[0].(map[string]any); row["name"] != "next/ping" {
			t.Fatalf("row: %v", rows[0])
		}
		got, err := dagcbor.Encode(m["rows"])
		if err != nil {
			t.Fatal(err)
		}
		if own := v.eventsOf("t", latest); string(got) != string(own) {
			t.Fatalf("p read %x; t's own events %x", got, own)
		}
		tTip, nodeTip := v.tipOf("t"), v.tipOf(v.h.Node())
		// A check at CHECK reads t's fact by name.
		if r := v.post("/@p/factscheck", nil); r.status != 418 || !has(r.body, "ERR_SEEN", "rows 1 next/ping") {
			t.Fatalf("check: %s", r)
		}
		// A check keeps the record it read as p's own block: the request is taken.
		if r := v.post("/@p/keep", nil); r.status != 200 {
			t.Fatalf("keep: %s", r)
		}
		// A step is refused by the kernel (the host is never asked).
		if r := v.post("/@p/factsstep", nil); r.status != 200 || !has(r.body, "facts: a step reads only what its instance holds") {
			t.Fatalf("step: %s", r)
		}
		// p's reads wrote nothing in t or the node.
		if v.tipOf("t") != tTip || v.tipOf(v.h.Node()) != nodeTip {
			t.Fatal("t's or the node's log moved by p's reads")
		}

		// Nothing wired: refused.
		v.appGranted("q", []any{"facts"})
		wantFactsError(t, v.factsRead("q"), "facts: the facts service failed", "no instance is wired to q")
		if r := v.post("/@q/keep", nil); r.status != 418 || !has(r.body, "no instance is wired to q") {
			t.Fatalf("keep unwired: %s", r)
		}

		// The wired instance stopped: refused; started again: read.
		ctx := context.Background()
		if err := v.h.StopInstance(ctx, "t"); err != nil {
			t.Fatal(err)
		}
		wantFactsError(t, v.factsRead("p"), "the instance t wired to p is stopped")
		if err := v.h.StartInstance(ctx, "t"); err != nil {
			t.Fatal(err)
		}
		if rows := rowsOf(t, v.factsRead("p")); len(rows) != 1 {
			t.Fatalf("after the start: %v", rows)
		}

		// Wired to a handle with no state: refused.
		v.appGranted("r", []any{"facts"})
		v.wire("r", "nobody")
		wantFactsError(t, v.factsRead("r"), "the instance nobody wired to r has no state")

		// No facts service held: the kernel refuses before the host is asked.
		v.app("ng", true)
		v.wire("ng", "t")
		wantFactsError(t, v.factsRead("ng"), "does not hold the facts service")
	})
}

// S1-b: the wiring is the host's record of an instance, written at its making — in process
// (CreateReading) and over the admin socket ("facts" in the create body) — and shown by the admin's
// list; a create that names no instance is refused and makes nothing.
func TestFactsWiringAtCreation(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		ctx := context.Background()
		img := image(t, apptest.Overlay(t))

		if _, err := v.h.CreateReading(ctx, "ov1", img, "tok"); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := v.h.FactsOf("ov1"); err != nil || !ok || got != "tok" {
			t.Fatalf("FactsOf(ov1) = %q %v %v", got, ok, err)
		}
		if _, err := v.h.CreateReading(ctx, "ov2", img, ""); !errors.Is(err, ErrFactsWiring) {
			t.Fatalf("no instance named: %v", err)
		}
		if _, ok, _ := v.h.Maker().Get("ov2"); ok {
			t.Fatal("ov2 was made")
		}

		body, err := adminPostBody(v.h.Socket(), map[string]any{"handle": "ov3", "image": img, "facts": "tok"})
		if err != nil {
			t.Fatal(err)
		}
		var in struct{ Facts string }
		if err := json.Unmarshal(body, &in); err != nil || in.Facts != "tok" {
			t.Fatalf("admin create: %s %v", body, err)
		}
		if got, ok, err := v.h.FactsOf("ov3"); err != nil || !ok || got != "tok" {
			t.Fatalf("FactsOf(ov3) = %q %v %v", got, ok, err)
		}
		if _, err := adminPostBody(v.h.Socket(), map[string]any{"handle": "ov4", "image": img, "facts": ""}); err == nil || !strings.Contains(err.Error(), "400") {
			t.Fatalf("admin create with facts \"\": %v", err)
		}
		// Made without: no wiring.
		if _, err := adminPostBody(v.h.Socket(), map[string]any{"handle": "ov5", "image": img}); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := v.h.FactsOf("ov5"); ok || err != nil {
			t.Fatalf("ov5 wired: %v %v", ok, err)
		}
	})
}

// factsApp: an app folder `next` (kernel-zig/test/call/next.wasm) that holds the facts service, with a
// read row /next/facts (factsevents: the wired instance's next/ping) and a root row /next/root.
func factsApp(t testing.TB) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "next")
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "next.wasm"), wasm, 0o644); err != nil {
		t.Fatal(err)
	}
	man := map[string]any{"kind": "app", "name": "next", "version": "0.1.0", "programs": map[string]any{"main": "bin/next.wasm"},
		"services": []any{"facts"}, "routes": []any{
			map[string]any{"kind": "read", "path": "/next/facts", "role": "anyone", "handler": "next.main.factsevents"},
			map[string]any{"kind": "request", "path": "/next/root", "role": "root", "handler": "next.main.handle"},
		}}
	b, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "etc", "app.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// signedBy: one `signed` POST of path (an empty dag-cbor map) from w to the instance h, handed in
// through ServeRecord: its status and body.
func (v *env) signedBy(w *wallet.CompletedProtoWallet, h, path string) reply {
	v.t.Helper()
	ctx := context.Background()
	iw, err := v.h.Keys().Wallet(h)
	if err != nil {
		v.t.Fatal(err)
	}
	id, err := iw.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		v.t.Fatal(err)
	}
	body := dagcbor.MustEncode(map[string]any{})
	hs := map[string]string{"content-type": "application/cbor"}
	sig, err := signed.Signature(ctx, w, id.PublicKey.Compressed(), map[string]any{"method": http.MethodPost, "path": path, "query": "", "headers": hs, "body": body})
	if err != nil {
		v.t.Fatal(err)
	}
	rw := httptest.NewRecorder()
	v.h.Front().ServeRecord(ctx, rw, h, 0, front.Record{Method: http.MethodPost, Path: path, Headers: hs, Body: body, Signature: sig})
	return reply{rw.Code, rw.Header(), rw.Body.Bytes()}
}

// BUILD-host-2 K1: an instance made wired AND granted in one call (CreateReadingGranting): it reads
// its wired instance's facts; its granted key's signed root request is taken with no claim; a claim
// by another key, and that key's root request, are refused. An instance made by CreateReading alone
// is unclaimed until someone claims it (the window K1 closes). No instance named: refused, nothing
// made.
func TestCreateReadingGranting(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		ctx := context.Background()
		v.app("t", true)
		if r := v.post("/@t/ping", nil); r.status != 200 {
			t.Fatal(r)
		}
		owner, other := apptest.Root(t), apptest.Root(t)
		ok, err := owner.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		if err != nil {
			t.Fatal(err)
		}
		grants := map[string][]string{"root": {hex.EncodeToString(ok.PublicKey.Compressed())}}
		img := image(t, factsApp(t))

		if _, err := v.h.CreateReadingGranting(ctx, "p", img, "t", grants); err != nil {
			t.Fatal(err)
		}
		if got, wired, err := v.h.FactsOf("p"); err != nil || !wired || got != "t" {
			t.Fatalf("FactsOf(p) = %q %v %v", got, wired, err)
		}
		// It reads t's facts, byte for byte as t's own events.
		r := v.get("/@p/next/facts")
		m, err := dagcbor.Map(r.body)
		if r.status != 200 || err != nil {
			t.Fatalf("/@p/next/facts: %s %v", r, err)
		}
		got, err := dagcbor.Encode(m["rows"])
		if err != nil {
			t.Fatal(err)
		}
		if rows := rowsOf(t, m); len(rows) != 1 {
			t.Fatalf("rows: %v", rows)
		}
		if own := v.eventsOf("t", map[string]any{"name": "next/ping", "latest": true}); string(got) != string(own) {
			t.Fatalf("p read %x; t's own events %x", got, own)
		}

		// Another key: its claim is refused (root held at birth, the kernel dropped the claim row:
		// boot_rules.zig:375-379) and so is its root request; nothing logged.
		tip := v.tipOf("p")
		if r := v.signedBy(other, "p", "/kernel/claim"); r.status != 404 || !has(r.body, "ERR_NOT_FOUND", "no row for this path") {
			t.Fatalf("another key's claim: %s", r)
		}
		if r := v.signedBy(other, "p", "/next/root"); r.status != 403 || !has(r.body, "ERR_FORBIDDEN", "role root") {
			t.Fatalf("another key's root request: %s", r)
		}
		if v.tipOf("p") != tip {
			t.Fatal("p's log moved by another key's requests")
		}
		// The granted key: its root request is taken, with no claim before it.
		if r := v.signedBy(owner, "p", "/next/root"); r.status != 200 || !has(r.body, "/next/root") {
			t.Fatalf("the granted key's root request: %s", r)
		}
		if v.tipOf("p") == tip {
			t.Fatal("the root request was not logged")
		}

		// CreateReading alone: unclaimed; the first claimant (here another key) takes root.
		if _, err := v.h.CreateReading(ctx, "q", img, "t"); err != nil {
			t.Fatal(err)
		}
		if r := v.signedBy(other, "q", "/kernel/claim"); r.status != 200 {
			t.Fatalf("a claim of an instance made without grants: %s", r)
		}
		if r := v.signedBy(owner, "q", "/next/root"); r.status == 200 {
			t.Fatalf("q is the claimant's, not owner's: %s", r)
		}

		// No instance named: refused, nothing made.
		if _, err := v.h.CreateReadingGranting(ctx, "s", img, "", grants); !errors.Is(err, ErrFactsWiring) {
			t.Fatalf("no instance named: %v", err)
		}
		if _, made, _ := v.h.Maker().Get("s"); made {
			t.Fatal("s was made")
		}
	})
}
