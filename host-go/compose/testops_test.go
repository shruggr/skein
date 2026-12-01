package compose

// The test-only control ops (I.19) over a running composed host's control socket, each against the library call
// it names on the same host; and the switch: unless SKEIN_TEST_CONTROL is exactly `on`, every one of them (and an
// application's own) answers byte for byte as an op the socket does not have.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/auth"
	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/control"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/signed"
	"github.com/shruggr/skein/host-go/wallet"
)

// allTestOps: every op I.19 names (the host's, built or not yet), and Open Exchange's two.
var allTestOps = []string{"settled", "create", "headers", "routes", "holders", "submit", "local", "proof", "status", "event", "catchup",
	"chain-tip", "hydrate", "forget-sessions", "p2p", "p2p-declare", "p2p-connect", "p2p-subscribers", "p2p-fetch", "p2p-fetch-body",
	"sync-reconnect", "frames", "fault", "idle", "folds-ensure"}

func keyOf(label string) *ec.PrivateKey {
	s := sha256.Sum256([]byte("gh10 test key: " + label))
	k, _ := ec.PrivateKeyFromBytes(s[:])
	return k
}

// defaultImageDir: the repository's images/default (what testhost.ts's DEFAULT_IMAGE_DIR names).
func defaultImageDir(t *testing.T) string {
	_, file, _, _ := runtime.Caller(0)
	d := filepath.Join(filepath.Dir(file), "..", "..", "images", "default")
	if _, err := os.Stat(filepath.Join(d, "etc", "routes.json")); err != nil {
		t.Skip("no images/default here")
	}
	return d
}

// open: a composed host on a fresh home, served (router on a free loopback port, host.sock).
func open(t *testing.T, vars map[string]string, more func(*Config)) *Host {
	t.Helper()
	home := t.TempDir()
	vars["SKEIN_HOME"] = home
	vars["SKEIN_MASTER_KEY"] = hex.EncodeToString(keyOf("master").Serialize())
	vars["SKEIN_ROUTER_PORT"] = "0"
	vars["SKEIN_ROUTER_BIND"] = "127.0.0.1"
	vars["SKEIN_ARC_URL"] = "off"
	vars["SKEIN_NETWORK"] = "regtest"
	if _, ok := vars["SKEIN_LIBP2P"]; !ok {
		vars["SKEIN_LIBP2P"] = "off" // no node on any network unless a test asks (then loopback: gotogo_test.go)
	}
	c, _, err := FromVars(vars)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	c.Log = func(s, l string) { testLinesMu.Lock(); lines = append(lines, "["+s+"] "+l); testLinesMu.Unlock() }
	if more != nil {
		more(&c)
	}
	h, err := Open(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	if err := h.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.testLines = &lines
	return h
}

// raw: one line to host.sock, its answer line.
func raw(t *testing.T, h *Host, line string) string {
	t.Helper()
	c, err := net.Dial("unix", filepath.Join(h.Config.Home, control.Socket))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// op: one test op; its answer decoded (numbers as json.Number).
func op(t *testing.T, h *Host, fields map[string]any) map[string]any {
	t.Helper()
	l, _ := json.Marshal(fields)
	a := raw(t, h, string(l))
	d := json.NewDecoder(strings.NewReader(a))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		t.Fatalf("%s: %q: %v", l, a, err)
	}
	return m
}

func ok(t *testing.T, a map[string]any) map[string]any {
	t.Helper()
	if a["ok"] != true {
		t.Fatalf("refused: %v", a)
	}
	delete(a, "ok")
	return a
}

func refused(t *testing.T, a map[string]any, text string) {
	t.Helper()
	if a["ok"] != false || a["error"] != text {
		t.Fatalf("want {ok: false, error: %q}, got %v", text, a)
	}
}

// testLinesMu: the lines a test host's Log collects come from the host's goroutines (the machines' notices).
var testLinesMu sync.Mutex

func linesOf(h *Host) []string {
	testLinesMu.Lock()
	defer testLinesMu.Unlock()
	return append([]string(nil), *h.testLines...)
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func TestTestControlSwitch(t *testing.T) {
	for _, v := range []string{"", "off", "ON", "On", "1", "true", "yes", " on", "on ", "on\n", "enabled"} {
		c, _, err := FromVars(map[string]string{"SKEIN_HOME": t.TempDir(), "SKEIN_MASTER_KEY": "01", "SKEIN_ARC_URL": "off", "SKEIN_TEST_CONTROL": v})
		if err != nil {
			t.Fatalf("%q: %v", v, err)
		}
		if c.TestControl {
			t.Fatalf("SKEIN_TEST_CONTROL=%q switched the test ops on", v)
		}
	}
	c, _, err := FromVars(map[string]string{"SKEIN_HOME": t.TempDir(), "SKEIN_MASTER_KEY": "01", "SKEIN_ARC_URL": "off", "SKEIN_TEST_CONTROL": "on"})
	if err != nil || !c.TestControl {
		t.Fatalf("on: %v %v", c.TestControl, err)
	}
}

// With the switch off (unset, and set to anything but `on`), every test op — and an application's own, given in
// Config.Ops — is answered exactly as an op the socket does not have.
func TestTestOpsOffAnswerAsUnknown(t *testing.T) {
	appOps := func(c *Config) {
		c.Ops = func(op string, line map[string]any) (any, error) { return door.Obj{{K: "app", V: op}}, nil }
	}
	for _, v := range []string{"", "off", "ON", "1"} {
		vars := map[string]string{}
		if v != "" {
			vars["SKEIN_TEST_CONTROL"] = v
		}
		h := open(t, vars, appOps)
		if h.Config.TestControl {
			t.Fatalf("%q: on", v)
		}
		unknown := raw(t, h, `{"op":"no-such-op"}`)
		if unknown != `{"ok":false,"error":"want {op: \"message\", handle, request}"}`+"\n" {
			t.Fatalf("the unknown op's answer: %q", unknown)
		}
		for _, name := range allTestOps {
			for _, line := range []string{`{"op":"` + name + `"}`, `{"op":"` + name + `","handle":"a","dir":"/x","txid":"00","raws":[],"at":0}`} {
				if a := raw(t, h, line); a != unknown {
					t.Fatalf("SKEIN_TEST_CONTROL=%q: %s answered %q, not as an unknown op", v, line, a)
				}
			}
		}
		for _, l := range linesOf(h) {
			if strings.Contains(l, "TEST-ONLY") {
				t.Fatalf("the test ops' line with the switch off: %s", l)
			}
		}
		h.Close()
	}
}

// The ops reach nobody over HTTP: the router answers an op's line as it answers any request.
func TestTestOpsNotOverHTTP(t *testing.T) {
	h := open(t, map[string]string{"SKEIN_TEST_CONTROL": "on"}, nil)
	for _, path := range []string{"/", "/settled", "/create", "/@a/settled", "/control", "/host.sock"} {
		resp, err := httpPost("http://127.0.0.1:"+itoa(h.Port())+path, `{"op":"settled"}`)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(resp, `"ok":true`) {
			t.Fatalf("POST %s answered an op: %s", path, resp)
		}
	}
}

func TestTestOps(t *testing.T) {
	img := defaultImageDir(t)
	h := open(t, map[string]string{"SKEIN_TEST_CONTROL": "on"}, func(c *Config) {
		c.Ops = func(op string, line map[string]any) (any, error) {
			if op == "idle" {
				return nil, nil
			}
			return nil, control.ErrUnknownOp
		}
	})
	found := false
	for _, l := range linesOf(h) {
		if strings.Contains(l, "TEST-ONLY") && strings.Contains(l, "SKEIN_TEST_CONTROL=on") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no line says the test ops are on: %q", linesOf(h))
	}

	// Unknown, not yet built, the application's, and field checks.
	refused(t, op(t, h, map[string]any{"op": "no-such-op"}), control.Want)
	refused(t, op(t, h, map[string]any{"op": "catchup", "handle": "a"}), "no enabled instance a")
	for _, o := range []map[string]any{{"op": "p2p", "handle": "a"}, {"op": "frames"}, {"op": "sync-reconnect", "handle": "a", "app": "x", "topic": "t", "peer": "p"},
		{"op": "fault", "match": "/x", "when": "after", "once": true}, {"op": "p2p-subscribers", "handle": "a", "topic": "t"}} {
		refused(t, op(t, h, o), errNoLibp2p.Error()) // SKEIN_LIBP2P=off
	}
	refused(t, op(t, h, map[string]any{"op": "fault", "match": "/x", "when": "during", "once": true}), "fault: when is not before|after")
	refused(t, op(t, h, map[string]any{"op": "p2p-fetch", "handle": "a", "peer": "p", "method": "GET", "url": "/", "headers": map[string]any{"a": 1}, "body": ""}), "p2p-fetch: headers is not object")
	if a := ok(t, op(t, h, map[string]any{"op": "idle"})); len(a) != 0 {
		t.Fatalf("idle: %v", a)
	}
	refused(t, op(t, h, map[string]any{"op": "create", "dir": img}), "create: handle missing")
	refused(t, op(t, h, map[string]any{"op": "create", "handle": "a", "dir": img, "extra": 1}), "create: no field extra")
	refused(t, op(t, h, map[string]any{"op": "create", "handle": "a", "dir": img, "libp2p": "maybe"}), "create: libp2p is not on|off")
	refused(t, op(t, h, map[string]any{"op": "headers", "raws": []string{"!!"}, "at": 0}), "headers: raws is not base64")

	// settled
	if a := ok(t, op(t, h, map[string]any{"op": "settled"})); len(a) != 0 {
		t.Fatalf("settled: %v", a)
	}

	// create: owned with topics and libp2p off; unowned.
	owner := wallet.New(keyOf("owner"), wallet.Options{})
	a := ok(t, op(t, h, map[string]any{"op": "create", "handle": "a", "dir": img, "owner": owner.IdentityKey(), "topics": []string{"tm_x", "ls_x"}, "libp2p": "off"}))
	if a["identity"] != h.Config.Keys.Identity("a") || len(a) != 1 {
		t.Fatalf("create a: %v", a)
	}
	row, has := h.Row("a")
	if !has || row.Topics == nil || *row.Topics != `["tm_x","ls_x"]` || row.Libp2p == nil || *row.Libp2p != "off" || row.Store != h.Config.Store {
		t.Fatalf("a's row: %+v", row)
	}
	ok(t, op(t, h, map[string]any{"op": "create", "handle": "b", "dir": img}))
	if a := op(t, h, map[string]any{"op": "create", "handle": "b", "dir": img}); a["ok"] != false {
		t.Fatalf("create b again: %v", a)
	}

	// hydrate
	if a := ok(t, op(t, h, map[string]any{"op": "hydrate", "handle": "a"})); len(a) != 0 {
		t.Fatalf("hydrate: %v", a)
	}
	_, herr := h.Hydrate("zz")
	refused(t, op(t, h, map[string]any{"op": "hydrate", "handle": "zz"}), herr.Error())

	// routes: the loaded machine's table, as dag-json
	l, _ := h.Hydrate("a")
	_, rows, err := l.Machine.Routes()
	if err != nil {
		t.Fatal(err)
	}
	r := ok(t, op(t, h, map[string]any{"op": "routes", "handle": "a"}))
	got, _ := json.Marshal(r["result"])
	var want []any
	for _, row := range rows {
		j, _ := cbor.EncodeDagJSON(row)
		var v any
		json.Unmarshal(j, &v)
		want = append(want, v)
	}
	wb, _ := json.Marshal(want)
	if !bytes.Equal(got, wb) || len(rows) == 0 {
		t.Fatalf("routes:\n op  %s\n lib %s", got, wb)
	}

	// headers, chain-tip
	if _, err := h.HostTip(); err != nil {
		t.Fatal(err)
	}
	refused(t, op(t, h, map[string]any{"op": "chain-tip"}), "no host chain")
	raws := regtestHeaders(3)
	enc := make([]string, len(raws))
	for i, x := range raws {
		enc[i] = b64(x)
	}
	if a := ok(t, op(t, h, map[string]any{"op": "headers", "raws": enc, "at": 0})); len(a) != 0 {
		t.Fatalf("headers: %v", a)
	}
	ok(t, op(t, h, map[string]any{"op": "settled"}))
	tip, err := h.HostTip()
	if err != nil || tip == nil || tip.Height != 3 {
		t.Fatalf("the host chain after headers: %+v %v", tip, err)
	}
	ct := ok(t, op(t, h, map[string]any{"op": "chain-tip"}))
	if ct["height"] != json.Number("3") || ct["hash"] != tip.Hash || ct["root"] != cbor.CID(tip.Root).String() {
		t.Fatalf("chain-tip %v, HostTip %+v", ct, tip)
	}
	if a2 := ok(t, op(t, h, map[string]any{"op": "chain-tip", "handle": "a"})); !reflect.DeepEqual(a2, ct) {
		t.Fatalf("chain-tip a %v, the host's %v", a2, ct)
	}
	_, herr2 := h.Hydrate("zz")
	refused(t, op(t, h, map[string]any{"op": "chain-tip", "handle": "zz"}), herr2.Error())

	// holders
	hl := ok(t, op(t, h, map[string]any{"op": "holders", "txid": strings.Repeat("ab", 32)}))
	if !reflect.DeepEqual(hl["result"], []any{}) || len(h.HoldersOf(strings.Repeat("ab", 32))) != 0 {
		t.Fatalf("holders: %v", hl)
	}

	// submit: the library's verdict (a refusal writes nothing, so the call made again answers the same)
	beef := []byte{1, 2, 3}
	sv := ok(t, op(t, h, map[string]any{"op": "submit", "handle": "a", "path": "/overlay/submit", "beef": b64(beef)}))
	v := h.SubmitBeef("a", "/overlay/submit", beef)
	if sv["verdict"] != v.Verdict || str(sv["reason"]) != v.Reason || str(sv["code"]) != v.Code || sv["entry"] != nil || v.Entry != nil {
		t.Fatalf("submit: op %v, library %+v", sv, v)
	}

	// local: the claim of b (committed), the second claim (refused), a stranger at a root row (refused), a
	// record that is not dag-cbor (an error), no instance (an error).
	bid, _ := hex.DecodeString(h.Config.Keys.Identity("b"))
	claimer := wallet.New(keyOf("claimer"), wallet.Options{})
	rec, err := signed.Claim(claimer, bid, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rb, _ := cbor.Encode(rec)
	la := ok(t, op(t, h, map[string]any{"op": "local", "handle": "b", "record": b64(rb)}))
	lb, _ := h.Hydrate("b")
	btip, _ := lb.Machine.Tip()
	if la["entry"] != cbor.CID(btip).String() || la["status"] == nil || la["body"] == nil || la["reason"] != nil {
		t.Fatalf("local claim: %v (tip %s)", la, cbor.CID(btip))
	}
	rec2, _ := signed.Claim(claimer, bid, "", "", nil)
	rb2, _ := cbor.Encode(rec2)
	lr := ok(t, op(t, h, map[string]any{"op": "local", "handle": "b", "record": b64(rb2)}))
	_, _, lerr := h.MessageLocal("b", rb2)
	var rf *door.Refused
	if !errors.As(lerr, &rf) {
		t.Fatalf("the second claim, by the library: %v", lerr)
	}
	if lr["entry"] != nil || lr["status"] != json.Number(itoa(rf.Answer.Status)) || str(lr["reason"]) != rf.Answer.Reason || str(lr["code"]) != rf.Answer.Code || lr["body"] != "" || lr["reason"] == nil {
		t.Fatalf("local refused: op %v, library %+v", lr, rf.Answer)
	}
	aid, _ := hex.DecodeString(h.Config.Keys.Identity("a"))
	stranger := wallet.New(keyOf("stranger"), wallet.Options{})
	sr, _ := signed.Request(stranger, aid, signed.Payload("POST", "/kernel/route", map[string]any{"x": 1}, "", nil), nil, nil)
	sb, _ := cbor.Encode(sr)
	ls := ok(t, op(t, h, map[string]any{"op": "local", "handle": "a", "record": b64(sb)}))
	if ls["entry"] != nil || ls["reason"] == nil || ls["status"] == json.Number("200") {
		t.Fatalf("local, a stranger at a root row: %v", ls)
	}
	refused(t, op(t, h, map[string]any{"op": "local", "handle": "a", "record": b64([]byte{0xff})}), "the request is not dag-cbor")
	refused(t, op(t, h, map[string]any{"op": "local", "handle": "zz", "record": b64(sb)}), "no instance zz")

	// proof and status: the library's answer (with no chain app, a refusal: nothing written, the same again)
	proof := map[string]any{"kind": "proof", "txid": strings.Repeat("cd", 32), "path": []byte{0}}
	pb, _ := cbor.Encode(proof)
	pa := op(t, h, map[string]any{"op": "proof", "handle": "a", "proof": b64(pb)})
	pe, perr := h.OfferProof("a", proof)
	switch {
	case perr != nil:
		refused(t, pa, perr.Error())
	case pe == nil:
		if p := ok(t, pa); p["taken"] != false {
			t.Fatalf("proof: %v", p)
		}
	default:
		t.Fatalf("a proof taken with no chain app: %x", pe)
	}
	refused(t, op(t, h, map[string]any{"op": "proof", "handle": "a", "proof": b64([]byte{0x01})}), "proof: proof is not a record (a map)")
	body := map[string]any{"kind": "status", "txid": strings.Repeat("ef", 32), "txStatus": "REJECTED", "extraInfo": "a test"}
	bb, _ := cbor.Encode(body)
	st := op(t, h, map[string]any{"op": "status", "handle": "a", "body": b64(bb)})
	se, serr := h.StatusRequest("a", body)
	if serr != nil {
		refused(t, st, serr.Error())
	} else if s := ok(t, st); s["entry"] == nil || se == nil {
		t.Fatalf("status: %v", s)
	}

	// event: Host.AdmitEvent. An instance from an image with the test app (its event row next/event): the event
	// committed (its entry the log's tip); an event no row takes, refused as the library refuses it (nothing
	// written, so the call made again answers the same); a record that is not a map; no instance.
	ok(t, op(t, h, map[string]any{"op": "create", "handle": "e", "dir": appImageDir(t), "owner": owner.IdentityKey()}))
	ev := map[string]any{"kind": "event", "n": int64(1)}
	eb, _ := cbor.Encode(ev)
	ea := ok(t, op(t, h, map[string]any{"op": "event", "handle": "e", "name": "next/event", "event": b64(eb)}))
	le, _ := h.Hydrate("e")
	etip, _ := le.Machine.Tip()
	if ea["entry"] != cbor.CID(etip).String() || len(ea) != 1 {
		t.Fatalf("event committed: %v (tip %s)", ea, cbor.CID(etip))
	}
	er := ok(t, op(t, h, map[string]any{"op": "event", "handle": "e", "name": "next/no-such-event", "event": b64(eb)}))
	_, eerr := h.AdmitEvent("e", "next/no-such-event", ev)
	var erf *door.Refused
	if !errors.As(eerr, &erf) {
		t.Fatalf("an event no row takes, by the library: %v", eerr)
	}
	if er["refused"] != true || er["entry"] != nil || er["status"] != json.Number(itoa(erf.Answer.Status)) || str(er["code"]) != erf.Answer.Code || str(er["reason"]) != erf.Answer.Reason {
		t.Fatalf("event refused: op %v, library %+v", er, erf.Answer)
	}
	if etip2, _ := le.Machine.Tip(); !bytes.Equal(etip2, etip) {
		t.Fatal("a refused event wrote an entry")
	}
	refused(t, op(t, h, map[string]any{"op": "event", "handle": "e", "name": "next/event", "event": b64([]byte{0x01})}), "event: event is not a record (a map)")
	refused(t, op(t, h, map[string]any{"op": "event", "handle": "e", "name": "next/event"}), "event: event missing")
	_, zerr := h.AdmitEvent("zz", "next/event", ev)
	refused(t, op(t, h, map[string]any{"op": "event", "handle": "zz", "name": "next/event", "event": b64(eb)}), zerr.Error())

	t.Logf("submit %v · local claim %v · second claim %v · a stranger %v · proof %v · status %v · event %v, %v", sv, la, lr, ls, pa, st, ea, er)

	// forget-sessions
	h.Front.Sessions().Put("a", "nonce", authSession())
	if h.Front.Sessions().Size("a") != 1 {
		t.Fatal("no session put")
	}
	if a := ok(t, op(t, h, map[string]any{"op": "forget-sessions", "handle": "a"})); len(a) != 0 || h.Front.Sessions().Size("a") != 0 {
		t.Fatalf("forget-sessions: %v, %d left", a, h.Front.Sessions().Size("a"))
	}

	// `message` is as it was beside the test ops.
	if a := raw(t, h, `{"op":"message"}`); a != `{"ok":false,"error":"a message names its instance (handle)"}`+"\n" {
		t.Fatalf("message: %q", a)
	}
}

// appImageDir: an image directory with the default image's rows and the test app (programs/test/next-app, its
// event row next/event) installed by folder, as host_test.go appImage writes one.
func appImageDir(t *testing.T) string {
	t.Helper()
	def := defaultImageDir(t)
	next, err := filepath.Abs(filepath.Join(def, "..", "..", "programs", "test", "next-app"))
	if err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(filepath.Join(d, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	rows, err := os.ReadFile(filepath.Join(def, "etc", "routes.json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"routes.json": rows, "config.json": []byte("{}"), "apps.json": []byte(`{"install":[` + strconv.Quote(next) + `]}`)} {
		if err := os.WriteFile(filepath.Join(d, "etc", name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func str(v any) string { s, _ := v.(string); return s }

// regtestHeaders: the regtest genesis and n headers mined on it (first-cut.test.ts mine).
func regtestHeaders(n int) [][]byte {
	g, _ := hex.DecodeString("0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4adae5494dffff7f2002000000")
	out := [][]byte{g}
	target := new(big.Int).Lsh(big.NewInt(0x7fffff), 8*(0x20-3))
	for i := 1; i <= n; i++ {
		h := make([]byte, 80)
		binary.LittleEndian.PutUint32(h[0:], 1)
		copy(h[4:36], dsha(out[len(out)-1]))
		root := sha256.Sum256([]byte{byte(i)})
		copy(h[36:68], root[:])
		binary.LittleEndian.PutUint32(h[68:], uint32(1_790_200_000+i*600))
		binary.LittleEndian.PutUint32(h[72:], 0x207fffff)
		for nonce := uint32(0); ; nonce++ {
			binary.LittleEndian.PutUint32(h[76:], nonce)
			d := dsha(h)
			rev := make([]byte, 32)
			for j := range d {
				rev[j] = d[31-j]
			}
			if new(big.Int).SetBytes(rev).Cmp(target) <= 0 {
				break
			}
		}
		out = append(out, h)
	}
	return out
}

func dsha(b []byte) []byte {
	a := sha256.Sum256(b)
	c := sha256.Sum256(a[:])
	return c[:]
}

func itoa(n int) string { return strconv.Itoa(n) }

func httpPost(url, body string) (string, error) {
	r, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	return strconv.Itoa(r.StatusCode) + " " + string(b), err
}

func authSession() auth.Session {
	return auth.Session{Client: "02" + strings.Repeat("11", 32), ClientNonce: "n"}
}
