package slice

// The messagebox app (skein-messagebox `next`, event-first; agent-env plans/accounts-next/wp/M1-plan.md,
// MB2-plan.md) on the Go host, in an instance installing skein-onboard beside it (a key is hosted once it
// registered through the onboard app; the answer wait 200 ms, since a registration with no certifier
// answers 202 only when it ends): the whole host as host.Start makes it, the real kernel, every request over real HTTP
// through the clients as they are — the stock @bsv/message-box-client (BRC-33 JSON) and 1sat-sdk's relay
// (BRC-231 dag-cbor), run by cmd/skein/testdata/messagebox.mjs — and then the instance's event index:
// one `in` fact per send, one `ack` fact per box acknowledged, the floor where the acknowledgments put it.
//
// SKEIN_MESSAGEBOX_DIR: the app folder (etc/app.json, bin/messagebox.wasm). SKEIN_ONBOARD_DIR: a
// skein-onboard folder (etc/app.json, bin/onboard.wasm, zig-out/dist/onboard). SKEIN_NODE_MODULES: a
// node_modules holding @bsv/sdk, @bsv/message-box-client, @ipld/dag-cbor and multiformats. Each unset:
// SKIPPED, naming it; set but unusable: FAILED. SKEIN_1SAT_SDK_DIR: a 1sat-sdk checkout, used read
// only — its relay.ts run in place, and its installed message-box-client run as a second stock client;
// unset: that part is SKIPPED and says so; set but unusable: FAILED.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

const (
	messageboxEnv  = "SKEIN_MESSAGEBOX_DIR"
	nodeModulesEnv = "SKEIN_NODE_MODULES"
	oneSatEnv      = "SKEIN_1SAT_SDK_DIR"
	mbHandle       = "accounts"
)

func messageboxApp(t testing.TB) string { return apptest.App(t, messageboxEnv, "bin/messagebox.wasm") }

func TestMessagebox(t *testing.T) {
	messageboxApp(t) // the variable named and the app's files there, or skip / fail
	onboard := mbOnboard(t)
	node, modules, oneSat := mbClients(t)
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{app: messageboxApp, answer: 200 * time.Millisecond})
		img := mbImage(t, onboard, messageboxApp(t))
		if _, err := e.h.Maker().Create(context.Background(), mbHandle, img); err != nil {
			t.Fatal(err)
		}
		e.madeHere(mbHandle)
		_, port, err := net.SplitHostPort(strings.TrimPrefix(e.base, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		out := mbHarness(t, node, filepath.Join("..", "cmd", "skein", "testdata", "messagebox.mjs"), "http://"+mbHandle+".localhost:"+port, modules, oneSat)
		mbCheck(t, out, oneSat != "", func(q map[string]any) []mbRow {
			var rows []mbRow
			e.view(mbHandle, func(c *pool.Call, ok func(kernel.Reply, error) any) {
				rows = mbRows(t, ok(c.Op("events", q)))
			})
			return rows
		})
	})
}

// ------------------------------------------------------------------ the clients

// mbClients: node, SKEIN_NODE_MODULES, and SKEIN_1SAT_SDK_DIR ("" when unset) — or skip / fail.
func mbClients(t *testing.T) (node, modules, oneSat string) {
	t.Helper()
	modules = os.Getenv(nodeModulesEnv)
	if modules == "" {
		t.Skipf("%s is not set: set it to a node_modules directory holding @bsv/sdk and @bsv/message-box-client to run this test", nodeModulesEnv)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("%s=%s but no node on PATH: %v", nodeModulesEnv, modules, err)
	}
	for _, p := range []string{"@bsv/sdk", "@bsv/message-box-client", "@ipld/dag-cbor", "multiformats"} {
		if _, err := os.Stat(filepath.Join(modules, p, "package.json")); err != nil {
			t.Fatalf("%s=%s: no %s there: %v", nodeModulesEnv, modules, p, err)
		}
	}
	oneSat = os.Getenv(oneSatEnv)
	if oneSat == "" {
		t.Run("1sat-sdk", func(t *testing.T) {
			t.Skipf("%s is not set: the 1sat-sdk relay and the stock client of its install are not run", oneSatEnv)
		})
		return node, modules, ""
	}
	actions := filepath.Join(oneSat, "packages", "actions")
	for _, p := range []string{
		filepath.Join("src", "metanet", "relay.ts"),
		filepath.Join("node_modules", "@bsv", "sdk", "package.json"),
		filepath.Join("node_modules", "@bsv", "message-box-client", "package.json"),
		filepath.Join("node_modules", "@ipld", "dag-cbor", "package.json"),
	} {
		if _, err := os.Stat(filepath.Join(actions, p)); err != nil {
			t.Fatalf("%s=%s: no packages/actions/%s there: %v", oneSatEnv, oneSat, p, err)
		}
	}
	return node, modules, oneSat
}

type mbRun struct {
	Install, Client, Sdk, A, B string
	Inbox, BoxTwo              []string
	Reack, Unhosted            string
	K, Late                    string
}

type mbRelay struct {
	File, Sha256, Sdk, D, E string
	MessageID               string `json:"messageId"`
	Unhosted                string
}

type mbOut struct {
	C     string
	Runs  []mbRun
	Relay *mbRelay
}

// mbHarness: the clients against origin; their JSON line.
func mbHarness(t *testing.T, node, script, origin, modules, oneSat string) mbOut {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	args := []string{script, origin, modules}
	if oneSat != "" {
		args = append(args, oneSat)
	}
	cmd := exec.CommandContext(ctx, node, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("the clients: %v\n%s", err, stderr.String())
	}
	var out mbOut
	if err := json.Unmarshal(stdout, &out); err != nil {
		t.Fatalf("the clients said %q: %v\n%s", stdout, err, stderr.String())
	}
	return out
}

// ------------------------------------------------------------------ the event index

type mbRow struct {
	name   string
	s, i   int64
	thread cid.Cid
	cid    string
	rec    map[string]any
}

func mbRows(t testing.TB, v any) []mbRow {
	t.Helper()
	xs, ok := v.([]any)
	if !ok {
		t.Fatalf("events: %T", v)
	}
	var out []mbRow
	for _, x := range xs {
		m := x.(map[string]any)
		p := m["place"].(map[string]any)
		c := m["cid"].(cid.Cid)
		rec, _ := m["record"].(map[string]any)
		out = append(out, mbRow{name: m["name"].(string), s: p["s"].(int64), i: p["i"].(int64), thread: p["thread"].(cid.Cid), cid: c.String(), rec: rec})
	}
	return out
}

func mbName(kind, keyHex, box string) string {
	return "messagebox/" + kind + "/" + keyHex + "/" + hex.EncodeToString([]byte(box))
}

func cidStrings(t testing.TB, v any) []string {
	t.Helper()
	xs, _ := v.([]any)
	out := []string{}
	for _, x := range xs {
		out = append(out, x.(cid.Cid).String())
	}
	return out
}

func same(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

// mbAck: the one ack fact of a box, its floor the place of `at`, `acked` exactly ids, `above` empty.
func mbAck(t testing.TB, q func(map[string]any) []mbRow, keyHex, box string, at mbRow, ids []string) mbRow {
	t.Helper()
	acks := q(map[string]any{"name": mbName("ack", keyHex, box)})
	if len(acks) != 1 {
		t.Fatalf("%s: %d ack facts, want 1", box, len(acks))
	}
	r := acks[0].rec
	f, ok := r["floor"].(map[string]any)
	if !ok || f["s"] != at.s || f["i"] != at.i || f["thread"] != at.thread {
		t.Fatalf("%s: floor %v, want the place of %s (%d, %d)", box, r["floor"], at.cid, at.s, at.i)
	}
	if got := cidStrings(t, r["acked"]); !same(got, ids) {
		t.Fatalf("%s: acked %v, want %v", box, got, ids)
	}
	if got := cidStrings(t, r["above"]); len(got) != 0 {
		t.Fatalf("%s: above %v, want none", box, got)
	}
	if r["box"] != box {
		t.Fatalf("ack box %v, want %q", r["box"], box)
	}
	return acks[0]
}

// mbCheck: what the clients did, and the instance's event index after it.
func mbCheck(t testing.TB, out mbOut, oneSat bool, q func(map[string]any) []mbRow) {
	t.Helper()
	want := 1
	if oneSat {
		want = 2
	}
	if len(out.Runs) != want {
		t.Fatalf("%d stock-client runs, want %d", len(out.Runs), want)
	}
	facts := 0
	for _, r := range out.Runs {
		t.Logf("stock client: @bsv/message-box-client %s on @bsv/sdk %s (%s)", r.Client, r.Sdk, r.Install)
		if !strings.Contains(r.Unhosted, "HTTP 403 (ERR_ACCOUNT_REQUIRED)") {
			t.Fatalf("%s: a send to an unhosted key: %q", r.Install, r.Unhosted)
		}
		if r.Reack == "" {
			t.Fatalf("%s: acknowledging an acknowledged id did not fail", r.Install)
		}
		inbox := q(map[string]any{"name": mbName("in", r.B, "inbox")})
		two := q(map[string]any{"name": mbName("in", r.B, "box two")})
		if len(inbox) != 2 || len(two) != 1 {
			t.Fatalf("%s: %d inbox and %d box-two in facts, want 2 and 1", r.Install, len(inbox), len(two))
		}
		if !same([]string{inbox[0].cid, inbox[1].cid}, r.Inbox) || two[0].cid != r.BoxTwo[0] {
			t.Fatalf("%s: the in facts %v %v are not the ids listed %v %v", r.Install, inbox, two, r.Inbox, r.BoxTwo)
		}
		for _, x := range append(inbox, two...) {
			if x.rec["sender"] == nil || hex.EncodeToString(x.rec["sender"].([]byte)) != r.A || x.rec["json"] != true {
				t.Fatalf("%s: in fact %s: %v", r.Install, x.cid, x.rec)
			}
		}
		a1 := mbAck(t, q, r.B, "inbox", inbox[0], r.Inbox[:1])
		a2 := mbAck(t, q, r.B, "box two", two[0], r.BoxTwo)
		if a1.s != a2.s || a1.i == a2.i {
			t.Fatalf("%s: the two ack facts are not one request's (one step): (%d, %d) (%d, %d)", r.Install, a1.s, a1.i, a2.s, a2.i)
		}
		// Hosted = the onboard app's key fact: B's and K's (K's after its refusal), one message to K.
		if !strings.Contains(r.Late, "HTTP 403 (ERR_ACCOUNT_REQUIRED)") {
			t.Fatalf("%s: a send to K before it registered: %q", r.Install, r.Late)
		}
		mbHostedFact(t, q, r.B, 1)
		k := mbHostedFact(t, q, r.K, 1)
		toK := q(map[string]any{"name": mbName("in", r.K, "inbox")})
		if len(toK) != 1 || toK[0].s <= k.s {
			t.Fatalf("%s: K's in facts %v (its key fact at s %d)", r.Install, toK, k.s)
		}
		facts += 5 + 1
	}
	mbHostedFact(t, q, out.C, 0)
	for _, kind := range []string{"in", "ack"} {
		if n := len(q(map[string]any{"prefix": "messagebox/" + kind + "/" + out.C + "/"})); n != 0 {
			t.Fatalf("the unhosted key has %d %s facts", n, kind)
		}
	}
	if oneSat {
		r := out.Relay
		if r == nil {
			t.Fatal("the relay did not run")
		}
		t.Logf("1sat-sdk relay %s (sha256 %s) on @bsv/sdk %s", r.File, r.Sha256, r.Sdk)
		if !strings.Contains(r.Unhosted, "sendMessage 403") {
			t.Fatalf("relay: a send to an unhosted key: %q", r.Unhosted)
		}
		in := q(map[string]any{"name": mbName("in", r.E, "transaction-delivery")})
		if len(in) != 1 || in[0].cid != r.MessageID || hex.EncodeToString(in[0].rec["sender"].([]byte)) != r.D || in[0].rec["json"] != nil {
			t.Fatalf("relay: in facts %v, want one, %s from %s", in, r.MessageID, r.D)
		}
		mbAck(t, q, r.E, "transaction-delivery", in[0], []string{r.MessageID})
		mbHostedFact(t, q, r.E, 1)
		facts += 2
	} else if out.Relay != nil {
		t.Fatal("the relay ran without a 1sat-sdk checkout")
	}
	if n := len(q(map[string]any{"prefix": "messagebox/"})); n != facts {
		t.Fatalf("%d messagebox facts, want %d", n, facts)
	}
}

// mbHostedFact: the onboard app's key fact of keyHex (what makes it hosted): exactly want of them; the
// last when there is one.
func mbHostedFact(t testing.TB, q func(map[string]any) []mbRow, keyHex string, want int) mbRow {
	t.Helper()
	rows := q(map[string]any{"name": "onboard/key/" + keyHex})
	if len(rows) != want {
		t.Fatalf("onboard/key/%s: %d facts, want %d", keyHex, len(rows), want)
	}
	if want == 0 {
		return mbRow{}
	}
	r := rows[len(rows)-1]
	if b, _ := r.rec["subject"].([]byte); hex.EncodeToString(b) != keyHex || r.rec["app"] != "onboard" {
		t.Fatalf("onboard/key/%s: %v", keyHex, r.rec)
	}
	return r
}

// ------------------------------------------------------------------ the image: skein-onboard and the messagebox

// mbOnboardEnv: the skein-onboard folder the messagebox test registers its keys through (MB2).
const mbOnboardEnv = "SKEIN_ONBOARD_DIR"

// mbOnboard: a copy of SKEIN_ONBOARD_DIR's zig-out/dist/onboard with its config.onboard written for the
// test (next has no install-time config) — or skip (unset) / fail (unusable).
func mbOnboard(t *testing.T) string {
	t.Helper()
	apptest.App(t, mbOnboardEnv, "bin/onboard.wasm")
	dist := filepath.Join(os.Getenv(mbOnboardEnv), "zig-out", "dist", "onboard")
	if _, err := os.Stat(filepath.Join(dist, "etc", "app.json")); err != nil {
		t.Fatalf("%s=%s: no zig-out/dist/onboard (run zig build dist there): %v", mbOnboardEnv, os.Getenv(mbOnboardEnv), err)
	}
	app := filepath.Join(t.TempDir(), "onboard")
	if err := os.CopyFS(app, os.DirFS(dist)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(app, "etc", "app.json")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	// Without `messagebox` every registration is 503 ERR_NO_MESSAGEBOX.
	m["config"] = map[string]any{"onboard": map[string]any{"domain": "localhost", "origin": "http://accounts.localhost",
		"messagebox": "http://accounts.localhost/messagebox"}}
	if b, err = json.MarshalIndent(m, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return app
}

// mbImage: an image installing the apps given over skein's default rows; no root rows of its own.
func mbImage(t testing.TB, apps ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "image")
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"routes.json", "config.json"} {
		b, err := os.ReadFile(filepath.Join(root, "images", "default", "etc", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "etc", f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	abs := make([]string, len(apps))
	for i, a := range apps {
		x, err := filepath.Abs(a)
		if err != nil {
			t.Fatal(err)
		}
		abs[i] = x
	}
	b, _ := json.Marshal(map[string]any{"install": abs})
	if err := os.WriteFile(filepath.Join(dir, "etc", "apps.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}
