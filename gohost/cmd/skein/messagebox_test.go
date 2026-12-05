package main

// The messagebox app (skein-messagebox `next`, event-first; agent-env plans/accounts-next/wp/M1-plan.md,
// MB2-plan.md) through the BUILT binary: `skein run` with no chain node (a messagebox needs none) and a
// 200 ms answer wait, `skein create accounts <an image installing skein-onboard and the messagebox>` (the
// default image's rows; the onboard app from SKEIN_ONBOARD_DIR's zig-out/dist/onboard with its
// config.onboard written for the test; the messagebox's zig-out/dist/messagebox) — a key is hosted once it
// registered through the onboard app — then the clients as they are against
// http://accounts.localhost:<port> — the stock @bsv/message-box-client (BRC-33 JSON) and 1sat-sdk's relay
// (BRC-231 dag-cbor), run by testdata/messagebox.mjs. After the binary stops, its home is opened in this
// process and the instance's event index read: one `in` fact per send, one `ack` fact per box
// acknowledged, the floor where the acknowledgments put it.
//
// SKEIN_MESSAGEBOX_DIR: the app folder (etc/app.json, bin/messagebox.wasm, zig-out/dist/messagebox).
// SKEIN_ONBOARD_DIR: a skein-onboard folder (etc/app.json, bin/onboard.wasm, zig-out/dist/onboard).
// SKEIN_NODE_MODULES: a node_modules holding @bsv/sdk, @bsv/message-box-client, @ipld/dag-cbor
// and multiformats. Each unset: SKIPPED, naming it; set but unusable: FAILED. SKEIN_1SAT_SDK_DIR: a
// 1sat-sdk checkout, used read only — its relay.ts run in place, and its installed message-box-client
// run as a second stock client; unset: that part is SKIPPED and says so; set but unusable: FAILED.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

const (
	messageboxEnv = "SKEIN_MESSAGEBOX_DIR"
	oneSatEnv     = "SKEIN_1SAT_SDK_DIR"
	mbHandle      = "accounts"
)

func TestBinaryMessagebox(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	apptest.App(t, messageboxEnv, "bin/messagebox.wasm") // the variable named and the app's files there, or skip / fail
	appRoot := os.Getenv(messageboxEnv)
	if _, err := os.Stat(filepath.Join(appRoot, "zig-out", "dist", "messagebox", "etc", "app.json")); err != nil {
		t.Fatalf("%s=%s: no zig-out/dist/messagebox (run zig build dist there): %v", messageboxEnv, appRoot, err)
	}
	node, modules, oneSat := mbClients(t)
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	home := filepath.Join(t.TempDir(), "home")
	img := mbImage(t, mbOnboard(t), filepath.Join(appRoot, "zig-out", "dist", "messagebox"))
	p := runHost(t, bin, "-home", home, "-listen", "127.0.0.1:"+port, "-answer-wait", "200ms")
	if out, err := exec.Command(bin, "create", "-home", home, mbHandle, img).CombinedOutput(); err != nil || !strings.Contains(string(out), `"handle":"accounts"`) {
		t.Fatalf("create: %v %s", err, out)
	}
	out := mbHarness(t, node, filepath.Join("testdata", "messagebox.mjs"), "http://"+mbHandle+".localhost:"+port, modules, oneSat)
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}

	// The binary's home, opened here: the instance's event index as the binary left it.
	h, err := host.Start(context.Background(), host.Config{Home: home, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := h.Stop(ctx); err != nil {
			t.Errorf("stop: %v", err)
		}
	}()
	mbCheck(t, out, oneSat != "", func(q map[string]any) []mbRow {
		var rows []mbRow
		err := h.Pool().View(context.Background(), mbHandle, func(c *pool.Call) error {
			r, err := c.Op("events", q)
			if err != nil {
				return err
			}
			if r.Error != "" {
				t.Fatalf("events %v: %s", q, r.Error)
			}
			v, err := r.Value()
			if err != nil {
				return err
			}
			rows = mbRows(t, v)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	})
}

// ------------------------------------------------------------------ the clients

// mbClients: node, SKEIN_NODE_MODULES, and SKEIN_1SAT_SDK_DIR ("" when unset) — or skip / fail.
func mbClients(t *testing.T) (node, modules, oneSat string) {
	t.Helper()
	modules = os.Getenv(NodeModulesEnv)
	if modules == "" {
		t.Skipf("%s is not set: set it to a node_modules directory holding @bsv/sdk and @bsv/message-box-client to run this test", NodeModulesEnv)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("%s=%s but no node on PATH: %v", NodeModulesEnv, modules, err)
	}
	for _, p := range []string{"@bsv/sdk", "@bsv/message-box-client", "@ipld/dag-cbor", "multiformats"} {
		if _, err := os.Stat(filepath.Join(modules, p, "package.json")); err != nil {
			t.Fatalf("%s=%s: no %s there: %v", NodeModulesEnv, modules, p, err)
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

// ------------------------------------------------------------------ the rest of the standard API (L3)

// TestBinaryMessageboxAPI: the rest of the standard MessageBox API that the app serves
// (skein-messagebox L3; agent-env plans/accounts-next/wp/L3-plan.md) through the BUILT binary, as
// TestBinaryMessagebox runs it (its own home and instance), the clients as they are run by
// testdata/messagebox-api.mjs; then the instance's event index. The same variables and rules.
func TestBinaryMessageboxAPI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	apptest.App(t, messageboxEnv, "bin/messagebox.wasm")
	appRoot := os.Getenv(messageboxEnv)
	if _, err := os.Stat(filepath.Join(appRoot, "zig-out", "dist", "messagebox", "etc", "app.json")); err != nil {
		t.Fatalf("%s=%s: no zig-out/dist/messagebox (run zig build dist there): %v", messageboxEnv, appRoot, err)
	}
	node, modules, oneSat := mbClients(t)
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	home := filepath.Join(t.TempDir(), "home")
	img := mbImage(t, mbOnboard(t), filepath.Join(appRoot, "zig-out", "dist", "messagebox"))
	p := runHost(t, bin, "-home", home, "-listen", "127.0.0.1:"+port, "-answer-wait", "200ms")
	if out, err := exec.Command(bin, "create", "-home", home, mbHandle, img).CombinedOutput(); err != nil || !strings.Contains(string(out), `"handle":"accounts"`) {
		t.Fatalf("create: %v %s", err, out)
	}
	raw := mbHarnessRaw(t, node, filepath.Join("testdata", "messagebox-api.mjs"), "http://"+mbHandle+".localhost:"+port, modules, oneSat)
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}
	var out mbAPIOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("the clients said %q: %v", raw, err)
	}

	h, err := host.Start(context.Background(), host.Config{Home: home, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := h.Stop(ctx); err != nil {
			t.Errorf("stop: %v", err)
		}
	}()
	mbAPICheck(t, out, oneSat != "", func(q map[string]any) []mbRow {
		var rows []mbRow
		err := h.Pool().View(context.Background(), mbHandle, func(c *pool.Call) error {
			r, err := c.Op("events", q)
			if err != nil {
				return err
			}
			if r.Error != "" {
				t.Fatalf("events %v: %s", q, r.Error)
			}
			v, err := r.Value()
			if err != nil {
				return err
			}
			rows = mbRows(t, v)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	})
}

// mbHarnessRaw: a harness against origin; its JSON line, as printed.
func mbHarnessRaw(t *testing.T, node, script, origin, modules, oneSat string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
	return stdout
}

type mbAPIRun struct {
	Install, Client, Sdk, A, G, B, F string
	PagedIDs                         []string `json:"pagedIds"`
	PagedAcked                       []string `json:"pagedAcked"`
	OnePage                          string   `json:"onePage"`
	Agent                            string
	Blocked, BlockedChecked          string
	GBlocked                         string `json:"gBlocked"`
	Paid, ANotify                    string
	CSet                             string   `json:"cSet"`
	BatchIDs                         []string `json:"batchIds"`
	T1, T2                           string
	CRegister                        string `json:"cRegister"`
	Devices                          struct{ B1, B2, F2 int64 }
}

type mbAPIRelay struct {
	File, Sha256, Sdk, D, E string
	IDs                     []string `json:"ids"`
}

type mbAPIOut struct {
	C     string
	Runs  []mbAPIRun
	Relay *mbAPIRelay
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

// mbOnboardEnv: the skein-onboard folder the messagebox tests register their keys through (MB2).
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

// mbImage: an image installing the apps given (absolute folders) over skein's default rows; no root rows
// of its own (the clients use the apps' rows: /onboard/register, /messagebox/…).
func mbImage(t *testing.T, apps ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "image")
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"routes.json", "config.json"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "images", "default", "etc", f))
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

// mbDevice: a device registration fact's name.
func mbDevice(key, token string) string {
	return "messagebox/device/" + key + "/" + hex.EncodeToString([]byte(token))
}

// mbPerm: a permission fact's name (sender "" for the box-wide one).
func mbPerm(recipient, box, sender string) string {
	if sender == "" {
		sender = "all"
	}
	return "messagebox/perm/" + recipient + "/" + hex.EncodeToString([]byte(box)) + "/" + sender
}

func mbCids(rows []mbRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.cid)
	}
	return out
}

// mbAPICheck: what the clients did, and the instance's event index after it.
func mbAPICheck(t testing.TB, out mbAPIOut, oneSat bool, q func(map[string]any) []mbRow) {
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
		// Paging: 7 in facts, the ids the client listed; one ack fact, the floor none (the oldest is
		// not acknowledged), above the 2nd and the 4th.
		paged := q(map[string]any{"name": mbName("in", r.B, "paged")})
		if !same(mbCids(paged), r.PagedIDs) || len(paged) != 7 {
			t.Fatalf("%s: paged in facts %v, the client listed %v", r.Install, mbCids(paged), r.PagedIDs)
		}
		acks := q(map[string]any{"name": mbName("ack", r.B, "paged")})
		if len(acks) != 1 || acks[0].rec["floor"] != nil || !same(cidStrings(t, acks[0].rec["above"]), r.PagedAcked) || !same(r.PagedAcked, []string{r.PagedIDs[1], r.PagedIDs[3]}) {
			t.Fatalf("%s: paged ack facts %v", r.Install, acks)
		}
		facts += 8
		mbHostedFact(t, q, r.B, 1)
		mbHostedFact(t, q, r.F, 1)
		for _, k := range []string{r.A, r.G} {
			mbHostedFact(t, q, k, 0)
		}

		// Permissions: the facts of the sets that were taken, none of the refused ones.
		sender := func(row mbRow) string {
			b, _ := row.rec["sender"].([]byte)
			return hex.EncodeToString(b)
		}
		fee := func(row mbRow) int64 { f, _ := row.rec["fee"].(int64); return f }
		permA := q(map[string]any{"name": mbPerm(r.B, "inbox", r.A)})
		if len(permA) != 2 || fee(permA[0]) != -1 || fee(permA[1]) != 0 || sender(permA[1]) != r.A ||
			permA[1].rec["created"] != permA[0].rec["at"] || permA[0].rec["created"] != permA[0].rec["at"] {
			t.Fatalf("%s: A's inbox permission facts %v", r.Install, permA)
		}
		wide := q(map[string]any{"name": mbPerm(r.B, "inbox", "")})
		if len(wide) != 1 || fee(wide[0]) != -1 || wide[0].rec["sender"] != nil || wide[0].rec["box"] != "inbox" {
			t.Fatalf("%s: the box-wide inbox permission facts %v", r.Install, wide)
		}
		note := q(map[string]any{"name": mbPerm(r.B, "notifications", r.A)})
		if len(note) != 1 || fee(note[0]) != -1 {
			t.Fatalf("%s: A's notifications permission facts %v", r.Install, note)
		}
		if odd := q(map[string]any{"name": mbPerm(r.B, "box two/\u00e9", r.G)}); len(odd) != 1 || odd[0].rec["box"] != "box two/\u00e9" {
			t.Fatalf("%s: the escaped box's permission facts %v", r.Install, odd)
		}
		if n := len(q(map[string]any{"prefix": "messagebox/perm/" + r.B + "/"})); n != 5 {
			t.Fatalf("%s: %d permission facts of B, want 5 (the positive fee refused)", r.Install, n)
		}
		for _, k := range []string{r.A, r.G, out.C} { // F's is the batch's
			if n := len(q(map[string]any{"prefix": "messagebox/perm/" + k + "/"})); n != 0 {
				t.Fatalf("%s: %d permission facts of %s", r.Install, n, k)
			}
		}
		// The blocked sends left nothing: B's inbox holds A's one allowed message; its notifications G's.
		inbox := q(map[string]any{"name": mbName("in", r.B, "inbox")})
		if len(inbox) != 1 || sender(inbox[0]) != r.A {
			t.Fatalf("%s: B's inbox in facts %v", r.Install, inbox)
		}
		notes := q(map[string]any{"name": mbName("in", r.B, "notifications")})
		if len(notes) != 1 || sender(notes[0]) != r.G {
			t.Fatalf("%s: B's notifications in facts %v", r.Install, notes)
		}
		for _, x := range []struct{ what, got, want string }{
			{"blocked send", r.Blocked, "HTTP 403 (ERR_DELIVERY_BLOCKED)"},
			{"blocked checked send", r.BlockedChecked, "You have been blocked"},
			{"G's blocked send", r.GBlocked, "HTTP 403 (ERR_DELIVERY_BLOCKED)"},
			{"positive fee", r.Paid, "does not take payments"},
			{"C's set", r.CSet, "HTTP 403"},
			{"A's denied notification", r.ANotify, "You have been blocked"},
		} {
			if !strings.Contains(x.got, x.want) {
				t.Fatalf("%s: %s: %q, want %q", r.Install, x.what, x.got, x.want)
			}
		}
		if len(r.Agent) != 66 {
			t.Fatalf("%s: the quote's delivery agent %q", r.Install, r.Agent)
		}
		facts += 5 + 2

		// The batch: one step's two in facts (the same request, places i 0 and 1), then B's alone.
		bNews := q(map[string]any{"name": mbName("in", r.B, "news")})
		fNews := q(map[string]any{"name": mbName("in", r.F, "news")})
		if len(bNews) != 2 || len(fNews) != 1 {
			t.Fatalf("%s: news in facts: B %d, F %d (want 2, 1)", r.Install, len(bNews), len(fNews))
		}
		if bNews[0].s != fNews[0].s || bNews[0].i != 0 || fNews[0].i != 1 || bNews[0].rec["request"] != fNews[0].rec["request"] || sender(fNews[0]) != r.A {
			t.Fatalf("%s: the batch's facts are not one step's: %v %v", r.Install, bNews[0], fNews[0])
		}
		if bNews[0].rec["body"] != fNews[0].rec["body"] {
			t.Fatalf("%s: the batch's two facts link different bodies", r.Install)
		}
		if fPerm := q(map[string]any{"prefix": "messagebox/perm/" + r.F + "/"}); len(fPerm) != 1 || fee(fPerm[0]) != -1 {
			t.Fatalf("%s: F's permission facts %v", r.Install, fPerm)
		}
		if len(r.BatchIDs) != 2 {
			t.Fatalf("%s: the batch's client ids %v", r.Install, r.BatchIDs)
		}
		facts += 3 + 1

		// Devices: B/t1 registered twice then unregistered (the id carried), B/t2 and F/t2 once each.
		t1 := q(map[string]any{"name": mbDevice(r.B, r.T1)})
		if len(t1) != 3 || t1[0].rec["id"] != nil || t1[0].s != r.Devices.B1 || t1[1].rec["id"] != r.Devices.B1 || t1[2].rec["id"] != r.Devices.B1 ||
			t1[0].rec["active"] != true || t1[1].rec["active"] != true || t1[2].rec["active"] != false ||
			t1[1].rec["created"] != t1[0].rec["at"] || t1[0].rec["token"] != r.T1 || t1[0].rec["device"] != "phone" || t1[0].rec["platform"] != "ios" {
			t.Fatalf("%s: B's t1 device facts %v (id %d)", r.Install, t1, r.Devices.B1)
		}
		b2 := q(map[string]any{"name": mbDevice(r.B, r.T2)})
		f2 := q(map[string]any{"name": mbDevice(r.F, r.T2)})
		if len(b2) != 1 || b2[0].s != r.Devices.B2 || len(f2) != 1 || f2[0].s != r.Devices.F2 || b2[0].rec["device"] != nil {
			t.Fatalf("%s: the t2 device facts B %v F %v", r.Install, b2, f2)
		}
		if n := len(q(map[string]any{"prefix": "messagebox/device/" + out.C + "/"})); n != 0 || !strings.Contains(r.CRegister, "HTTP 403") {
			t.Fatalf("%s: C's device facts %d, its register %q", r.Install, n, r.CRegister)
		}
		facts += 5
	}
	if oneSat {
		r := out.Relay
		if r == nil {
			t.Fatal("the relay did not run")
		}
		t.Logf("1sat-sdk relay %s (sha256 %s) on @bsv/sdk %s", r.File, r.Sha256, r.Sdk)
		mbHostedFact(t, q, r.E, 1)
		in := q(map[string]any{"name": mbName("in", r.E, "paged-cbor")})
		if !same(mbCids(in), r.IDs) || len(in) != 3 {
			t.Fatalf("relay: in facts %v, sent %v", mbCids(in), r.IDs)
		}
		acks := q(map[string]any{"name": mbName("ack", r.E, "paged-cbor")})
		if len(acks) != 1 {
			t.Fatalf("relay: %d ack facts", len(acks))
		}
		if f, ok := acks[0].rec["floor"].(map[string]any); !ok || f["s"] != in[2].s || f["i"] != in[2].i {
			t.Fatalf("relay: the floor %v, want the newest's place", acks[0].rec["floor"])
		}
		facts += 4
	} else if out.Relay != nil {
		t.Fatal("the relay ran without a 1sat-sdk checkout")
	}
	if n := len(q(map[string]any{"prefix": "messagebox/"})); n != facts {
		t.Fatalf("%d messagebox facts, want %d", n, facts)
	}
}
