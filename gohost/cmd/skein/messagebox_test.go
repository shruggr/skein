package main

// The messagebox app (skein-messagebox `next`, event-first; agent-env plans/accounts-next/wp/M1-plan.md,
// MB2-plan.md) through the BUILT binary: `skein run`, `accounts` made by a signed create to the host
// instance from an image installing skein-onboard, the messagebox and the signer app (apptest.Services:
// the default image's rows and onboard's own image rows; the onboard app
// from SKEIN_ONBOARD_DIR's zig-out/dist/onboard with its config.onboard written for the test; the
// messagebox's zig-out/dist/messagebox) — a key is hosted once it registered through the onboard app,
// which issues its certificate in the registration (onboard 0.8.0) — then the clients as they are against
// http://accounts.localhost:<port> — the stock @bsv/message-box-client (BRC-33 JSON) and 1sat-sdk's relay
// (BRC-231 dag-cbor), run by testdata/messagebox.mjs. After the binary stops, its home is opened in this
// process and the instance's event index read: one `in` fact per send, one `ack` fact per box
// acknowledged, the floor where the acknowledgments put it.
//
// SKEIN_MESSAGEBOX_DIR: the app folder (etc/app.json, bin/messagebox.wasm, zig-out/dist/messagebox).
// SKEIN_ONBOARD_DIR: a skein-onboard folder (etc/app.json, bin/onboard.wasm, zig-out/dist/onboard,
// image/etc/apps.json). SKEIN_SIGNER_DIR: a skein-signer folder (etc/app.json, bin/signer.wasm).
// SKEIN_NODE_MODULES: a node_modules holding @bsv/sdk, @bsv/message-box-client, @ipld/dag-cbor
// and multiformats. Each unset: SKIPPED, naming it; set but unusable: FAILED. SKEIN_1SAT_SDK_DIR: a
// 1sat-sdk checkout, used read only — its relay.ts run in place, and its installed message-box-client
// run as a second stock client; unset: that part is SKIPPED and says so; set but unusable: FAILED.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/store"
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
	img := apptest.Services(t, filepath.Join(t.TempDir(), "image"), mbConfig, filepath.Join(appRoot, "zig-out", "dist", "messagebox"))
	p := runHost(t, bin, "-home", home, "-network", "regtest", "-listen", "127.0.0.1:"+port, "-image", mbHandle+"="+img)
	hostCreate(t, p.addr, mbHandle, mbHandle)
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
		err := h.Pool().View(context.Background(), mbHandle, func(s store.View) error {
			rows = mbRows(t, s, eventsIn(t, s, q))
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
	KID                        string `json:"kId"`
	NotMine                    string
	Times                      map[string]string
	Raw                        []string
	BadJSON                    string `json:"badJson"`
	NoBody                     string
}

type mbRelay struct {
	File, Sha256, Sdk, D, E string
	MessageID               string `json:"messageId"`
	Unhosted, NonCanonical  string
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
	name    string
	tick, i int64
	at      string  // the version, "<tick>.<i>" (rows carry no cid since format 27)
	id      string  // an in fact's delivery id: its version, "<tick>.<i>"
	sender  string  // an in fact's proven sender (the walk), a permission's (its name), hex
	thread  string  // an in fact's thread (the walk)
	body    cid.Cid // an in fact's value: the message's body block
	value   any     // the fact's record, decoded (an in fact's: the body)
	linked  any     // an in fact's send: the block its stored request's body (the BRC-33 stored form) links
	sent    int64   // an in fact's send: its admitting step's time, ms (the walk)
	rec     map[string]any
}

// eventsIn: the facts of s that q names — {name} (one fact's versions) or {prefix} (every fact it
// starts), with `latest` only each name's newest — in version order, each {name, version: {tick, i},
// record: <decoded>, id: <the record's CID>} (the rows the kernel's old `events` op answered), read
// with store.Under.
func eventsIn(t testing.TB, s store.Store, q map[string]any) []any {
	t.Helper()
	name, exact := q["name"].(string)
	if !exact {
		name, _ = q["prefix"].(string)
	}
	fs, err := store.Under(s, name)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.FactAt
	for _, f := range fs {
		if exact && f.Name != name {
			continue
		}
		if n := len(out); q["latest"] == true && n > 0 && out[n-1].Name == f.Name {
			out[n-1] = f
			continue
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Tick < out[j].Tick || out[i].Tick == out[j].Tick && out[i].I < out[j].I
	})
	rows := []any{}
	for _, f := range out {
		rows = append(rows, map[string]any{"name": f.Name, "version": map[string]any{"tick": f.Tick, "i": f.I}, "record": getIn(t, s, f.Record), "id": f.Record})
	}
	return rows
}

// getIn: the block c of s, decoded (nil: not there).
func getIn(t testing.TB, s store.Store, c cid.Cid) any {
	t.Helper()
	b, ok, err := s.Get(c.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil
	}
	v, err := dagcbor.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// mbStepAt: the settled step at tick (`kernel/step` at (tick, 0)), read from s.
func mbStepAt(t testing.TB, s store.Store, tick int64) store.SettledStep {
	t.Helper()
	b, ok, err := s.Key(store.InstanceFactKey(store.StepFact, tick, 0))
	if err != nil || !ok {
		t.Fatalf("kernel/step at tick %d: %v (there: %v)", tick, err, ok)
	}
	v, err := dagcbor.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := v.(cid.Cid)
	if !ok {
		t.Fatalf("kernel/step at tick %d links no record: %v", tick, v)
	}
	st, err := store.ReadStep(s, c)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// mbSent: the request that made thread, as stored: its first step (its admitting step) arrived as the
// request record {kind, payload, signature}. The proven sender (hex): the signature's identityKey
// (brc104) or sender (signed); the step's time; and what the stored body's `body` links (the BRC-33
// type's stored form {before, body: <link>, after, literal?}).
func mbSent(t testing.TB, s store.Store, thread cid.Cid) (sender string, at int64, linked any) {
	t.Helper()
	f, ok, err := store.First(s, store.ThreadFacts+thread.String())
	if err != nil || !ok {
		t.Fatalf("thread %s: no steps: %v", thread, err)
	}
	made, err := store.ReadStep(s, f.Record)
	if err != nil {
		t.Fatal(err)
	}
	link, ok := made.Arrival["request"].(cid.Cid)
	if !ok {
		t.Fatalf("thread %s: its first step's arrival is no request: %v", thread, made.Arrival)
	}
	rec, _ := getIn(t, s, link).(map[string]any)
	payload, _ := rec["payload"].(map[string]any)
	stored, _ := payload["body"].(map[string]any)
	sig, _ := rec["signature"].(map[string]any)
	if k, ok := sig["identityKey"].([]byte); ok {
		return hex.EncodeToString(k), made.At, stored["body"]
	}
	if k, ok := sig["sender"].([]byte); ok {
		return hex.EncodeToString(k), made.At, stored["body"]
	}
	t.Fatalf("thread %s: its request has no proven sender: %v", thread, rec)
	return "", 0, nil
}

// mbRows: the rows of an eventsIn answer. An `in` fact's id is its version, `<tick>.<i>` (the
// skein-messagebox contract); its value its body block; its sender and time the walk's: the step at
// its tick gives its thread, the thread's admitting step's request the sender, its `at` the time. A
// permission's sender is its name's (the last segment; none for `all`).
func mbRows(t testing.TB, s store.Store, v any) []mbRow {
	t.Helper()
	xs, ok := v.([]any)
	if !ok {
		t.Fatalf("events: %T", v)
	}
	var out []mbRow
	for _, x := range xs {
		m := x.(map[string]any)
		p := m["version"].(map[string]any)
		rec, _ := m["record"].(map[string]any)
		tick, i := p["tick"].(int64), p["i"].(int64)
		row := mbRow{name: m["name"].(string), tick: tick, i: i, at: fmt.Sprintf("%d.%d", tick, i), rec: rec, value: m["record"]}
		switch {
		case strings.HasPrefix(row.name, "messagebox/in/"):
			th := mbStepAt(t, s, tick).Thread
			row.thread = th.String()
			row.id = strconv.FormatInt(tick, 10) + "." + strconv.FormatInt(i, 10)
			row.body, _ = m["id"].(cid.Cid)
			row.sender, row.sent, row.linked = mbSent(t, s, th)
		case strings.HasPrefix(row.name, "messagebox/perm/"):
			if seg := row.name[strings.LastIndexByte(row.name, '/')+1:]; seg != "all" {
				row.sender = seg
			}
		}
		out = append(out, row)
	}
	return out
}

// mbDelivery: an in fact as the design has it: its id its version, its value the one body block its
// send's stored request links, its sender `sender`.
func mbDelivery(t testing.TB, what string, x mbRow, sender string) {
	t.Helper()
	if x.id != x.at {
		t.Fatalf("%s: in fact %s: id %s", what, x.at, x.id)
	}
	if l, ok := x.linked.(cid.Cid); !ok || !x.body.Defined() || !l.Equals(x.body) {
		t.Fatalf("%s: in fact %s: value %s, its stored request links %v", what, x.at, x.body, x.linked)
	}
	if x.sender != sender {
		t.Fatalf("%s: in fact %s sent by %s, want %s", what, x.at, x.sender, sender)
	}
}

func mbName(kind, keyHex, box string) string {
	return "messagebox/" + kind + "/" + keyHex + "/" + hex.EncodeToString([]byte(box))
}

// mbVersions: a list of versions {tick, i} (an ack fact's `above` or `acked`) as "<tick>.<i>".
func mbVersions(t testing.TB, v any) []string {
	t.Helper()
	xs, _ := v.([]any)
	out := []string{}
	for _, x := range xs {
		m, _ := x.(map[string]any)
		tick, ok1 := m["tick"].(int64)
		i, ok2 := m["i"].(int64)
		if !ok1 || !ok2 || len(m) != 2 {
			t.Fatalf("not a version: %v", x)
		}
		out = append(out, fmt.Sprintf("%d.%d", tick, i))
	}
	return out
}

// mbAts: the versions of rows, "<tick>.<i>".
func mbAts(rows ...mbRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.at)
	}
	return out
}

func same(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

// mbAck: the one ack fact of a box, {floor, above, acked}: its floor the version of `at`, `acked`
// exactly the versions of the rows given, `above` empty.
func mbAck(t testing.TB, q func(map[string]any) []mbRow, keyHex, box string, at mbRow, acked ...mbRow) mbRow {
	t.Helper()
	acks := q(map[string]any{"name": mbName("ack", keyHex, box)})
	if len(acks) != 1 {
		t.Fatalf("%s: %d ack facts, want 1", box, len(acks))
	}
	r := acks[0].rec
	f, ok := r["floor"].(map[string]any)
	if !ok || len(f) != 2 || f["tick"] != at.tick || f["i"] != at.i {
		t.Fatalf("%s: floor %v, want the version of %s (%d, %d)", box, r["floor"], at.at, at.tick, at.i)
	}
	if got := mbVersions(t, r["acked"]); !same(got, mbAts(acked...)) {
		t.Fatalf("%s: acked %v, want %v", box, got, mbAts(acked...))
	}
	if got := mbVersions(t, r["above"]); len(got) != 0 {
		t.Fatalf("%s: above %v, want none", box, got)
	}
	if len(r) != 3 {
		t.Fatalf("%s: the ack fact %v holds more than {floor, above, acked}", box, r)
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
		// The check's refusal is plain: the stock client reports it as a failed send.
		if !strings.Contains(r.Unhosted, "Failed to send message.") || !strings.Contains(r.Unhosted, "plain 403") || !strings.Contains(r.Unhosted, "ERR_ACCOUNT_REQUIRED") {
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
		if !same([]string{inbox[0].id, inbox[1].id}, r.Inbox) || two[0].id != r.BoxTwo[0] {
			t.Fatalf("%s: the in facts %v %v are not the ids listed %v %v", r.Install, inbox, two, r.Inbox, r.BoxTwo)
		}
		// An in fact's value is the body block its send's stored request links (the stock client's
		// encrypted body); its sender and time are its send's step's, as the list gave them.
		for _, x := range append(inbox, two...) {
			mbDelivery(t, r.Install, x, r.A)
			if want := time.UnixMilli(x.sent).UTC().Format("2006-01-02T15:04:05.000Z"); r.Times[x.id] != want {
				t.Fatalf("%s: in fact %s listed at %q, its send's step at %s", r.Install, x.id, r.Times[x.id], want)
			}
			if _, ok := x.rec["encryptedMessage"].(string); !ok || len(x.rec) != 1 {
				t.Fatalf("%s: in fact %s's body %v", r.Install, x.id, x.rec)
			}
		}
		// The sends by hand to B's raw box: the ids listed; an id not B's and the bodies the type cannot
		// map refused.
		raw := q(map[string]any{"name": mbName("in", r.B, "raw")})
		if len(raw) != 2 || !same(mbIds(raw), r.Raw) {
			t.Fatalf("%s: raw in facts %v, listed %v", r.Install, mbIds(raw), r.Raw)
		}
		for _, x := range raw {
			mbDelivery(t, r.Install, x, r.A)
		}
		// An id not the caller's is treated as an unknown one: the stale id's answer, 400
		// ERR_INVALID_ACKNOWLEDGMENT "Message not found!".
		for _, x := range []struct{ what, got string }{{"B acknowledging K's message", r.NotMine}, {"a stale id", r.Reack}} {
			if !strings.Contains(x.got, "signed 400 ") || !strings.Contains(x.got, "ERR_INVALID_ACKNOWLEDGMENT") || !strings.Contains(x.got, "Message not found!") {
				t.Fatalf("%s: %s: %q", r.Install, x.what, x.got)
			}
		}
		if r.NotMine != r.Reack {
			t.Fatalf("%s: an id not the caller's %q, a stale one %q", r.Install, r.NotMine, r.Reack)
		}
		for _, x := range []struct{ what, got, code string }{{"not JSON", r.BadJSON, "ERR_BAD_BODY"}, {"no body", r.NoBody, "ERR_INVALID_MESSAGE_BODY"}} {
			if !strings.HasPrefix(x.got, "plain 400") || !strings.Contains(x.got, x.code) {
				t.Fatalf("%s: %s: %q", r.Install, x.what, x.got)
			}
		}
		a1 := mbAck(t, q, r.B, "inbox", inbox[0], inbox[0])
		a2 := mbAck(t, q, r.B, "box two", two[0], two[0])
		if a1.tick != a2.tick || a1.i == a2.i {
			t.Fatalf("%s: the two ack facts are not one request's (one step): (%d, %d) (%d, %d)", r.Install, a1.tick, a1.i, a2.tick, a2.i)
		}
		// Hosted = the onboard app's key fact: B's and K's (K's after its refusal), one message to K.
		if !strings.Contains(r.Late, "Failed to send message.") || !strings.Contains(r.Late, "plain 403") || !strings.Contains(r.Late, "ERR_ACCOUNT_REQUIRED") {
			t.Fatalf("%s: a send to K before it registered: %q", r.Install, r.Late)
		}
		mbHostedFact(t, q, r.B, 1)
		k := mbHostedFact(t, q, r.K, 1)
		toK := q(map[string]any{"name": mbName("in", r.K, "inbox")})
		if len(toK) != 1 || toK[0].tick <= k.tick || toK[0].id != r.KID {
			t.Fatalf("%s: K's in facts %v (its key fact at tick %d), K listed %s", r.Install, toK, k.tick, r.KID)
		}
		if n := len(q(map[string]any{"prefix": "messagebox/ack/" + r.K + "/"})); n != 0 {
			t.Fatalf("%s: K's message acknowledged by B: %d ack facts", r.Install, n)
		}
		facts += 5 + 2 + 1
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
		// The check's plain refusal, as AuthFetch throws it (its body in the message).
		if !strings.Contains(r.Unhosted, "HTTP 403") || !strings.Contains(r.Unhosted, "ERR_ACCOUNT_REQUIRED") {
			t.Fatalf("relay: a send to an unhosted key: %q", r.Unhosted)
		}
		in := q(map[string]any{"name": mbName("in", r.E, "transaction-delivery")})
		if len(in) != 1 || in[0].id != r.MessageID || in[0].sender != r.D || in[0].rec["amount"] != int64(1) || in[0].rec["note"] != "m1" || len(in[0].rec) != 2 {
			t.Fatalf("relay: in facts %v, want one, %s from %s", in, r.MessageID, r.D)
		}
		mbDelivery(t, "relay", in[0], r.D)
		if !strings.Contains(r.NonCanonical, "HTTP 400") || !strings.Contains(r.NonCanonical, "ERR_INVALID_MESSAGE_BODY") {
			t.Fatalf("relay: a non-canonical body: %q", r.NonCanonical)
		}
		mbAck(t, q, r.E, "transaction-delivery", in[0], in[0])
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
	img := apptest.Services(t, filepath.Join(t.TempDir(), "image"), mbConfig, filepath.Join(appRoot, "zig-out", "dist", "messagebox"))
	p := runHost(t, bin, "-home", home, "-network", "regtest", "-listen", "127.0.0.1:"+port, "-image", mbHandle+"="+img)
	hostCreate(t, p.addr, mbHandle, mbHandle)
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
		err := h.Pool().View(context.Background(), mbHandle, func(s store.View) error {
			rows = mbRows(t, s, eventsIn(t, s, q))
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
	// The onboard app's by its name (runtime stage B, objects: a content holds no `app`).
	if b, _ := r.rec["subject"].([]byte); hex.EncodeToString(b) != keyHex || !strings.HasPrefix(r.name, "onboard/") {
		t.Fatalf("onboard/key/%s: %v", keyHex, r.rec)
	}
	return r
}

// ------------------------------------------------------------------ the image: skein-onboard, the messagebox, the signer

// mbConfig: the onboard app's config.onboard for the test (without `messagebox` every registration is
// 503 ERR_NO_MESSAGEBOX).
var mbConfig = map[string]any{"domain": "localhost", "origin": "http://accounts.localhost", "messagebox": "http://accounts.localhost/messagebox"}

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

func mbIds(rows []mbRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.id)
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
		if !same(mbIds(paged), r.PagedIDs) || len(paged) != 7 {
			t.Fatalf("%s: paged in facts %v, the client listed %v", r.Install, mbIds(paged), r.PagedIDs)
		}
		acks := q(map[string]any{"name": mbName("ack", r.B, "paged")})
		if len(acks) != 1 || acks[0].rec["floor"] != nil || !same(mbVersions(t, acks[0].rec["above"]), mbAts(paged[1], paged[3])) || !same(r.PagedAcked, []string{r.PagedIDs[1], r.PagedIDs[3]}) {
			t.Fatalf("%s: paged ack facts %v", r.Install, acks)
		}
		facts += 8
		mbHostedFact(t, q, r.B, 1)
		mbHostedFact(t, q, r.F, 1)
		for _, k := range []string{r.A, r.G} {
			mbHostedFact(t, q, k, 0)
		}

		// Permissions: the facts of the sets that were taken, none of the refused ones; each {fee}, the
		// recipient, the box and the sender its name's.
		fee := func(row mbRow) int64 { f, _ := row.rec["fee"].(int64); return f }
		permA := q(map[string]any{"name": mbPerm(r.B, "inbox", r.A)})
		if len(permA) != 2 || fee(permA[0]) != -1 || fee(permA[1]) != 0 || permA[1].sender != r.A || len(permA[0].rec) != 1 || len(permA[1].rec) != 1 {
			t.Fatalf("%s: A's inbox permission facts %v", r.Install, permA)
		}
		wide := q(map[string]any{"name": mbPerm(r.B, "inbox", "")})
		if len(wide) != 1 || fee(wide[0]) != -1 || wide[0].sender != "" || len(wide[0].rec) != 1 {
			t.Fatalf("%s: the box-wide inbox permission facts %v", r.Install, wide)
		}
		note := q(map[string]any{"name": mbPerm(r.B, "notifications", r.A)})
		if len(note) != 1 || fee(note[0]) != -1 {
			t.Fatalf("%s: A's notifications permission facts %v", r.Install, note)
		}
		if odd := q(map[string]any{"name": mbPerm(r.B, "box two/\u00e9", r.G)}); len(odd) != 1 || fee(odd[0]) != -1 {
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
		if len(inbox) != 1 || inbox[0].sender != r.A {
			t.Fatalf("%s: B's inbox in facts %v", r.Install, inbox)
		}
		notes := q(map[string]any{"name": mbName("in", r.B, "notifications")})
		if len(notes) != 1 || notes[0].sender != r.G {
			t.Fatalf("%s: B's notifications in facts %v", r.Install, notes)
		}
		for _, x := range []struct{ what, got, want string }{
			// The check's refusal is plain: the stock client reports a failed send.
			{"blocked send", r.Blocked, "plain 403"},
			{"blocked send", r.Blocked, "ERR_DELIVERY_BLOCKED"},
			{"blocked send", r.Blocked, "Failed to send message."},
			{"blocked checked send", r.BlockedChecked, "You have been blocked"},
			{"G's blocked send", r.GBlocked, "plain 403"},
			{"G's blocked send", r.GBlocked, "ERR_DELIVERY_BLOCKED"},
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

		// The batch: one step's two in facts (the same step, positions i 1 and 2; one thread, one
		// request), both the one body block the request links, then B's alone.
		bNews := q(map[string]any{"name": mbName("in", r.B, "news")})
		fNews := q(map[string]any{"name": mbName("in", r.F, "news")})
		if len(bNews) != 2 || len(fNews) != 1 {
			t.Fatalf("%s: news in facts: B %d, F %d (want 2, 1)", r.Install, len(bNews), len(fNews))
		}
		if bNews[0].tick != fNews[0].tick || bNews[0].i != 1 || fNews[0].i != 2 || fNews[0].sender != r.A {
			t.Fatalf("%s: the batch's facts are not one step's: %v %v", r.Install, bNews[0], fNews[0])
		}
		if bNews[0].thread != fNews[0].thread {
			t.Fatalf("%s: the batch's two facts are not one send's: %v %v", r.Install, bNews[0], fNews[0])
		}
		mbDelivery(t, r.Install, bNews[0], r.A)
		mbDelivery(t, r.Install, fNews[0], r.A)
		if !bNews[0].body.Equals(fNews[0].body) || bNews[0].value != "hello all" {
			t.Fatalf("%s: the batch's two facts hold %s (%v) and %s", r.Install, bNews[0].body, bNews[0].value, fNews[0].body)
		}
		if fPerm := q(map[string]any{"prefix": "messagebox/perm/" + r.F + "/"}); len(fPerm) != 1 || fee(fPerm[0]) != -1 {
			t.Fatalf("%s: F's permission facts %v", r.Install, fPerm)
		}
		if len(r.BatchIDs) != 2 {
			t.Fatalf("%s: the batch's client ids %v", r.Install, r.BatchIDs)
		}
		facts += 3 + 1

		// Devices: B/t1 registered twice then unregistered (the id on every fact), B/t2 and F/t2 once
		// each; each {device, platform, active, id}, the key and the token its name's; an id is the
		// device's number among its key's devices.
		t1 := q(map[string]any{"name": mbDevice(r.B, r.T1)})
		if len(t1) != 3 || r.Devices.B1 != 1 || t1[0].rec["id"] != r.Devices.B1 || t1[1].rec["id"] != r.Devices.B1 || t1[2].rec["id"] != r.Devices.B1 ||
			t1[0].rec["active"] != true || t1[1].rec["active"] != true || t1[2].rec["active"] != false ||
			t1[0].rec["device"] != "phone" || t1[0].rec["platform"] != "ios" || len(t1[0].rec) != 4 {
			t.Fatalf("%s: B's t1 device facts %v (id %d)", r.Install, t1, r.Devices.B1)
		}
		b2 := q(map[string]any{"name": mbDevice(r.B, r.T2)})
		f2 := q(map[string]any{"name": mbDevice(r.F, r.T2)})
		if len(b2) != 1 || r.Devices.B2 != 2 || b2[0].rec["id"] != r.Devices.B2 || len(f2) != 1 || r.Devices.F2 != 1 || f2[0].rec["id"] != r.Devices.F2 || b2[0].rec["device"] != nil {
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
		if !same(mbIds(in), r.IDs) || len(in) != 3 {
			t.Fatalf("relay: in facts %v, sent %v", mbIds(in), r.IDs)
		}
		acks := q(map[string]any{"name": mbName("ack", r.E, "paged-cbor")})
		if len(acks) != 1 {
			t.Fatalf("relay: %d ack facts", len(acks))
		}
		if f, ok := acks[0].rec["floor"].(map[string]any); !ok || f["tick"] != in[2].tick || f["i"] != in[2].i {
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
