package slice

// The onboard app (skein-onboard `next`, event-first; agent-env plans/accounts-next/wp/ON1-plan.md) on
// the Go host: the whole host as host.Start makes it, the real kernel, every request over real HTTP
// through @bsv/sdk as the page uses it (cmd/skein/testdata/onboard.mjs), the host's certifier played
// by this test (go-sdk's BRC-52 code, a test key granted onboard.certifier), and then the instance's
// event index: the binding, key, issue, certificate and certified facts, nothing for a refusal.
//
// SKEIN_ONBOARD_DIR: the app folder (etc/app.json, bin/onboard.wasm, image/etc/apps.json for its root
// rows). SKEIN_NODE_MODULES: a node_modules holding @bsv/sdk and @ipld/dag-cbor. Each unset: SKIPPED,
// naming it; set but unusable: FAILED.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/internal/apptest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

const (
	onboardEnv = "SKEIN_ONBOARD_DIR"
	obHandle   = "accounts"
)

func onboardApp(t testing.TB) string { return apptest.App(t, onboardEnv, "bin/onboard.wasm") }

func TestOnboard(t *testing.T) {
	app := onboardApp(t) // the variable named and the app's files there, or skip / fail
	routes := obRootRoutes(t, os.Getenv(onboardEnv))
	obConfigure(t, app)
	node, modules := obClients(t)
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{app: onboardApp})
		cert := newObCertifier(t)
		img := obImage(t, filepath.Join(t.TempDir(), "img"), root, app, routes, cert.hex)
		if _, err := e.h.Maker().Create(context.Background(), obHandle, img); err != nil {
			t.Fatal(err)
		}
		cert.h = e.h
		cert.hold, cert.holdFor = "eve", 3*time.Second
		stop := cert.start()
		_, port, err := net.SplitHostPort(strings.TrimPrefix(e.base, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		a, _ := ec.NewPrivateKey()
		out := obHarness(t, node, filepath.Join("..", "cmd", "skein", "testdata", "onboard.mjs"), "http://"+obHandle+".localhost:"+port, modules,
			map[string]any{"mode": "full", "certifier": cert.hex, "a": a.Hex()})
		if err := stop(); err != nil {
			t.Fatalf("the certifier: %v", err)
		}
		t.Logf("harness: %+v; the certifier handed in %d certificates", out, cert.done)
		// A refusal writes nothing: the log holds one entry per registration answered 200 (4 of alice,
		// 5 races, eve) and none for the refusals (taken, a second handle, reserved, a bad signature,
		// another key, unsigned, each race's loser).
		regs := 0
		for _, x := range e.entriesAfter(obHandle, -1) {
			if row, _ := x.door()["row"].(map[string]any); row["path"] == "/account/register" {
				regs++
			}
		}
		if regs != 10 {
			t.Fatalf("%d registration entries in the log, want 10", regs)
		}
		obCheckFull(t, out, func(q map[string]any) []obRow {
			var rows []obRow
			e.view(obHandle, func(c *pool.Call, ok func(kernel.Reply, error) any) {
				rows = obRows(t, ok(c.Op("events", q)))
			})
			return rows
		})
	})
}

// obCheckFull: the instance's event index after the full run.
func obCheckFull(t testing.TB, out obOut, q func(map[string]any) []obRow) {
	t.Helper()
	n := func(name string) []obRow { return q(map[string]any{"name": name}) }
	alice := n("onboard/handle/alice")
	if len(alice) != 4 || len(out.Alice) != 4 {
		t.Fatalf("%d alice bindings, %d answered serials; want 4 and 4", len(alice), len(out.Alice))
	}
	answered := map[string]bool{}
	for _, s := range out.Alice {
		answered[s] = true
	}
	for _, r := range alice {
		s, _ := r.rec["serialNumber"].(string)
		if !answered[s] {
			t.Fatalf("binding %s: serial %q was not answered (%v)", r.cid, s, out.Alice)
		}
		obSerialIsRequest(t, r)
		if hex.EncodeToString(r.rec["subject"].([]byte)) != out.A || r.rec["domain"] != "localhost" || !strings.HasSuffix(r.rec["messagebox"].(string), "/messagebox") {
			t.Fatalf("binding %s: %v", r.cid, r.rec)
		}
	}
	if k := n("onboard/key/" + out.A); len(k) != 1 || k[0].rec["handle"] != "alice" {
		t.Fatalf("A's key facts: %v", k)
	}
	for name, want := range map[string]int{
		"onboard/certificate/alice": 4, "onboard/handle/bob": 0, "onboard/handle/id": 0,
		"onboard/handle/carol": 1, "onboard/certificate/carol": 1, "onboard/handle/eve": 1, "onboard/certificate/eve": 1,
		"onboard/profile/alice": 1, "onboard/profile/nobody": 0, "onboard/key/" + out.B: 0,
	} {
		if got := len(n(name)); got != want {
			t.Fatalf("%s: %d facts, want %d", name, got, want)
		}
	}
	if len(out.Race) != 5 {
		t.Fatalf("%d races, want 5", len(out.Race))
	}
	for _, r := range out.Race {
		b := n("onboard/handle/" + r.Handle)
		if len(b) != 1 || hex.EncodeToString(b[0].rec["subject"].([]byte)) != r.Winner || len(n("onboard/certificate/"+r.Handle)) != 1 {
			t.Fatalf("race %s: %d bindings, the winner %s", r.Handle, len(b), r.Winner)
		}
	}
	issues, certified := n("onboard/issue"), n("onboard/certified")
	if len(issues) != 10 || len(certified) != 10 {
		t.Fatalf("%d issues, %d certified; want 10 and 10", len(issues), len(certified))
	}
	for i, c := range certified {
		p, _ := c.rec["place"].(map[string]any)
		if c.rec["issue"] != issues[i].cidv || p["s"] != issues[i].s || p["i"] != issues[i].i || p["thread"] != issues[i].thread {
			t.Fatalf("certified %d: %v; the issue %s at (%d, %d)", i, c.rec, issues[i].cid, issues[i].s, issues[i].i)
		}
		b := issues[i].rec["binding"].(cid.Cid)
		found := false
		for _, x := range q(map[string]any{"name": "onboard/handle/" + issues[i].rec["handle"].(string)}) {
			found = found || x.cidv == b
		}
		if !found {
			t.Fatalf("issue %s names binding %s, which is not a fact of its handle", issues[i].cid, b)
		}
	}
	for _, c := range n("onboard/certificate/alice") {
		h, _ := c.rec["holder"].(map[string]any)
		if c.rec["certificate"] == nil || h["certificate"] == nil || h["keyringForSubject"] == nil || c.rec["binding"] == nil {
			t.Fatalf("certificate fact %s: %v", c.cid, c.rec)
		}
	}
}

// obSerialIsRequest: a binding's serial is base64 of the SHA-256 digest its request record's CID names.
func obSerialIsRequest(t testing.TB, r obRow) {
	t.Helper()
	req, ok := r.rec["request"].(cid.Cid)
	if !ok {
		t.Fatalf("binding %s: no request: %v", r.cid, r.rec)
	}
	d, err := obDigest(req)
	if err != nil {
		t.Fatal(err)
	}
	if r.rec["serialNumber"] != base64.StdEncoding.EncodeToString(d) {
		t.Fatalf("binding %s: serial %v, not of its request %s", r.cid, r.rec["serialNumber"], req)
	}
}

// ------------------------------------------------------------------ the image and the clients

// obRootRoutes: the root rows of the app folder's own image (image/etc/apps.json `routes`).
func obRootRoutes(t testing.TB, dir string) []any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "image", "etc", "apps.json"))
	if err != nil {
		t.Fatalf("%s=%s: image/etc/apps.json: %v", onboardEnv, dir, err)
	}
	var v struct{ Routes []any }
	if err := json.Unmarshal(b, &v); err != nil || len(v.Routes) == 0 {
		t.Fatalf("%s=%s: image/etc/apps.json has no routes (%v)", onboardEnv, dir, err)
	}
	return v.Routes
}

// obConfigure: the app copy's config.onboard for the test deployment (next has no install config).
func obConfigure(t testing.TB, app string) {
	t.Helper()
	p := filepath.Join(app, "etc", "app.json")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["config"] = map[string]any{"onboard": map[string]any{"domain": "localhost", "origin": "http://accounts.localhost",
		"messagebox": "http://accounts.localhost/messagebox", "name": "test host"}}
	if b, err = json.MarshalIndent(m, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// obImage: skein's default rows, the certifier's grant, the app installed with its root rows.
func obImage(t testing.TB, dir, skeinRoot, app string, routes []any, certifier string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(skeinRoot, "images", "default", "etc", "routes.json"))
	if err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(app)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]any{"grants": map[string]any{"onboard.certifier": []string{certifier}}})
	apps, _ := json.Marshal(map[string]any{"install": []string{abs}, "routes": routes})
	for f, v := range map[string][]byte{"routes.json": b, "config.json": cfg, "apps.json": apps} {
		if err := os.WriteFile(filepath.Join(dir, "etc", f), v, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// obClients: node and SKEIN_NODE_MODULES — or skip / fail.
func obClients(t *testing.T) (node, modules string) {
	t.Helper()
	modules = os.Getenv(nodeModulesEnv)
	if modules == "" {
		t.Skipf("%s is not set: set it to a node_modules directory holding @bsv/sdk and @ipld/dag-cbor to run this test", nodeModulesEnv)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("%s=%s but no node on PATH: %v", nodeModulesEnv, modules, err)
	}
	for _, p := range []string{"@bsv/sdk", "@ipld/dag-cbor"} {
		if _, err := os.Stat(filepath.Join(modules, p, "package.json")); err != nil {
			t.Fatalf("%s=%s: no %s there: %v", nodeModulesEnv, modules, p, err)
		}
	}
	return node, modules
}

type obOut struct {
	Mode, A, B, C, D, E string
	Alice               []string
	Carol, Eve          string
	Resolved, Thread    string
	Unsigned            int
	Race                []struct{ Handle, Winner string }
}

// obHarness: the harness against origin; its JSON line.
func obHarness(t testing.TB, node, script, origin, modules string, cfg map[string]any) obOut {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c, _ := json.Marshal(cfg)
	cmd := exec.CommandContext(ctx, node, script, origin, modules, string(c))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("the harness (%s): %v\n%s", cfg["mode"], err, stderr.String())
	}
	var out obOut
	if err := json.Unmarshal(stdout, &out); err != nil {
		t.Fatalf("the harness said %q: %v\n%s", stdout, err, stderr.String())
	}
	return out
}

// ------------------------------------------------------------------ the event index

type obRow struct {
	name   string
	s, i   int64
	thread cid.Cid
	cid    string
	cidv   cid.Cid
	rec    map[string]any
}

func obRows(t testing.TB, v any) []obRow {
	t.Helper()
	xs, ok := v.([]any)
	if !ok {
		t.Fatalf("events: %T", v)
	}
	var out []obRow
	for _, x := range xs {
		m := x.(map[string]any)
		p := m["place"].(map[string]any)
		c := m["cid"].(cid.Cid)
		rec, _ := m["record"].(map[string]any)
		out = append(out, obRow{name: m["name"].(string), s: p["s"].(int64), i: p["i"].(int64), thread: p["thread"].(cid.Cid), cid: c.String(), cidv: c, rec: rec})
	}
	return out
}

// ------------------------------------------------------------------ the certifier, played by the test
//
// What package C1 builds as a service: it reads the instance's onboard/issue facts from a marker,
// issues the BRC-52 certificate for each with go-sdk (the resolver's copy: plaintext fields; the
// holder's: IssueCertificateForSubject), and hands it in as a `signed` request (kernel-zig door.zig:
// [2, "metanet handles envelope"], key "send", counterparty anyone, over dag-cbor {sender, recipient,
// nonce, payload}) to POST /onboard/certified. Before gohost package H2 (Front.ServeRecord) is merged,
// nothing on `next` takes a handed-in record, so this TEST CODE offers the arrival through the exported
// pool as gohost/deliver does (Check, then Commit, in one job). When H2 lands this moves to
// Front.ServeRecord; nothing else changes.

const obHandleType = "XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC8="

type obCertifier struct {
	t       testing.TB
	key     *ec.PrivateKey
	w       *wallet.CompletedProtoWallet
	pub     *ec.PublicKey
	hex     string
	h       *host.Host
	handle  string
	marker  map[string]any
	hold    string
	holdFor time.Duration
	seen    map[string]time.Time
	done    int
}

func newObCertifier(t testing.TB) *obCertifier {
	t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		t.Fatal(err)
	}
	return &obCertifier{t: t, key: k, w: w, pub: k.PubKey(), hex: hex.EncodeToString(k.PubKey().Compressed()), handle: obHandle, seen: map[string]time.Time{}}
}

// start: the certifier polling until the returned stop is called; stop returns its first error.
func (c *obCertifier) start() func() error {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var first error
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			if _, err := c.pass(ctx); err != nil && ctx.Err() == nil {
				first = err
				return
			}
			select {
			case <-ctx.Done():
			case <-time.After(30 * time.Millisecond):
			}
		}
	}()
	return func() error {
		cancel()
		wg.Wait()
		return first
	}
}

// pass: every issue after the marker certified, in order (a held handle stops the pass until its
// time is up); how many.
func (c *obCertifier) pass(ctx context.Context) (int, error) {
	q := map[string]any{"name": "onboard/issue", "limit": 16}
	if c.marker != nil {
		q["after"] = c.marker
	}
	var rows []any
	err := c.h.Pool().View(ctx, c.handle, func(call *pool.Call) error {
		r, err := call.Op("events", q)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("events: %s", r.Error)
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		rows, _ = v.([]any)
		return nil
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, x := range rows {
		row := x.(map[string]any)
		rec := row["record"].(map[string]any)
		serial := rec["serialNumber"].(string)
		if rec["handle"] == c.hold {
			if _, ok := c.seen[serial]; !ok {
				c.seen[serial] = time.Now()
			}
			if time.Since(c.seen[serial]) < c.holdFor {
				return n, nil
			}
		}
		if err := c.certify(ctx, row); err != nil {
			return n, fmt.Errorf("issue %v: %w", row["cid"], err)
		}
		c.marker = row["place"].(map[string]any)
		c.done++
		n++
	}
	return n, nil
}

func obCertMap(x *certificates.Certificate) map[string]any {
	fs := map[string]any{}
	for k, v := range x.Fields {
		fs[string(k)] = string(v)
	}
	return map[string]any{"type": string(x.Type), "serialNumber": string(x.SerialNumber), "subject": hex.EncodeToString(x.Subject.Compressed()),
		"certifier": hex.EncodeToString(x.Certifier.Compressed()), "revocationOutpoint": x.RevocationOutpoint.String(), "fields": fs,
		"signature": hex.EncodeToString(x.Signature)}
}

// certify: both copies for the issue row, handed in.
func (c *obCertifier) certify(ctx context.Context, row map[string]any) error {
	rec := row["record"].(map[string]any)
	handle, domain, serial := rec["handle"].(string), rec["domain"].(string), rec["serialNumber"].(string)
	subject, err := ec.PublicKeyFromBytes(rec["subject"].([]byte))
	if err != nil {
		return err
	}
	b64 := base64.StdEncoding.EncodeToString
	plain := certificates.NewCertificate(obHandleType, wallet.StringBase64(serial), *subject, *c.pub, &transaction.Outpoint{},
		map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{"handle": wallet.StringBase64(b64([]byte(handle))), "domain": wallet.StringBase64(b64([]byte(domain)))}, nil)
	if err := plain.Sign(ctx, c.w); err != nil {
		return err
	}
	holder, err := certificates.IssueCertificateForSubject(ctx, c.w, wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: subject},
		map[string]string{"handle": handle, "domain": domain}, obHandleType, func(string) (*transaction.Outpoint, error) { return &transaction.Outpoint{}, nil }, serial)
	if err != nil {
		return err
	}
	ring := map[string]any{}
	for k, v := range holder.MasterKeyring {
		ring[string(k)] = string(v)
	}
	body, err := dagcbor.Encode(map[string]any{"issue": row["cid"].(cid.Cid), "place": row["place"], "certificate": obCertMap(plain),
		"holder": map[string]any{"certificate": obCertMap(&holder.Certificate), "keyringForSubject": ring}})
	if err != nil {
		return err
	}
	iw, err := c.h.Keys().Wallet(c.handle)
	if err != nil {
		return err
	}
	id, err := iw.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return err
	}
	return c.handIn(ctx, "/onboard/certified", body, id.PublicKey.Compressed())
}

// handIn: the `signed` request record, CHECK then COMMIT on the instance's queue (gohost/deliver's
// offer); an error unless committed. TEST CODE until H2's Front.ServeRecord.
func (c *obCertifier) handIn(ctx context.Context, path string, body, recipient []byte) error {
	payload := map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{"content-type": "application/cbor"}, "body": body}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sender := c.pub.Compressed()
	pre, err := dagcbor.Encode(map[string]any{"sender": sender, "recipient": recipient, "nonce": nonce, "payload": payload})
	if err != nil {
		return err
	}
	sig, err := c.w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "metanet handles envelope"},
		KeyID:      "send", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}}, Data: pre}, "")
	if err != nil {
		return err
	}
	now := time.Now()
	arrival := map[string]any{"time": []any{now.Unix(), int64(now.Nanosecond())}, "base": int64(0), "request": map[string]any{
		"kind": "request", "payload": payload, "signature": map[string]any{"scheme": "signed", "sender": sender, "recipient": recipient,
			"nonce": nonce, "signature": sig.Signature.Serialize()}}}
	return c.h.Pool().Job(ctx, c.handle, func(wr *pool.Writer) error {
		r, err := wr.Check(arrival)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("check: %s", r.Error)
		}
		fs, err := dagcbor.Fields(r.OK)
		if err != nil {
			return err
		}
		if ref, ok := fs["refused"]; ok {
			m, _ := dagcbor.Map(ref)
			return fmt.Errorf("check refused: %v", m)
		}
		ready, ok := fs["ready"]
		if !ok {
			return fmt.Errorf("check answered neither refused nor ready")
		}
		cm, err := wr.Commit(ready)
		if cm.Appended.Defined() {
			return nil
		}
		if err != nil {
			return err
		}
		if cm.Reply.Error != "" {
			return fmt.Errorf("commit: %s", cm.Reply.Error)
		}
		cf, err := dagcbor.Fields(cm.Reply.OK)
		if err != nil {
			return err
		}
		if _, ok := cf["committed"]; !ok {
			m, _ := dagcbor.Map(cm.Reply.OK)
			return fmt.Errorf("commit: %v", m)
		}
		return nil
	})
}

// obDigest: the SHA-256 digest a CID's multihash carries.
func obDigest(c cid.Cid) ([]byte, error) {
	b := c.Hash()
	if len(b) != 34 || b[0] != 0x12 || b[1] != 0x20 {
		return nil, fmt.Errorf("%s: not a sha2-256 multihash", c)
	}
	return b[2:], nil
}
