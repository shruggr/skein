package main

// The onboard app (skein-onboard `next`, event-first; agent-env plans/accounts-next/wp/ON1-plan.md
// section 7.3) on the BUILT `skein` binary, as TestBinaryMessagebox runs the messagebox. The stock
// binary runs no certifier and no HTTP path takes a `signed` record, so the registration's answer over
// the binary is a 202 (the thread still waits, -answer-wait 2s); the binary is then stopped, its home
// opened in process, and this test plays the host's certifier there (the same code as gohost/slice
// TestOnboard's: go-sdk's BRC-52 issuing, the `signed` record offered through the pool — TEST CODE
// until gohost package H2's Front.ServeRecord); the binary started again answers resolve with the
// certificate, a profile, search.
//
// SKEIN_ONBOARD_DIR: a skein-onboard folder with zig-out/dist/onboard (zig build dist) and
// image/etc/apps.json. SKEIN_NODE_MODULES: a node_modules holding @bsv/sdk and @ipld/dag-cbor. Each
// unset: SKIPPED; set but unusable: FAILED.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/internal/apptest"
	"github.com/shruggr/skein/gohost/pool"
)

const (
	onboardEnv = "SKEIN_ONBOARD_DIR"
	obHandle   = "accounts"
)

func TestBinaryOnboard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	apptest.App(t, onboardEnv, "bin/onboard.wasm") // the variable named and the app's files there, or skip / fail
	appRoot := os.Getenv(onboardEnv)
	dist := filepath.Join(appRoot, "zig-out", "dist", "onboard")
	if _, err := os.Stat(filepath.Join(dist, "etc", "app.json")); err != nil {
		t.Fatalf("%s=%s: no zig-out/dist/onboard (run zig build dist there): %v", onboardEnv, appRoot, err)
	}
	routes := obRootRoutes(t, appRoot)
	node, modules := obClients(t)
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	app := filepath.Join(t.TempDir(), "onboard")
	if err := os.CopyFS(app, os.DirFS(dist)); err != nil {
		t.Fatal(err)
	}
	obConfigure(t, app)
	cert := newObCertifier(t)
	img := obImage(t, filepath.Join(t.TempDir(), "img"), filepath.Join("..", "..", ".."), app, routes, cert.hex)
	home := filepath.Join(t.TempDir(), "home")
	a, _ := ec.NewPrivateKey()
	cfg := func(mode string) map[string]any {
		return map[string]any{"mode": mode, "certifier": cert.hex, "a": a.Hex()}
	}
	script := filepath.Join("testdata", "onboard.mjs")

	// 1. The binary: the reads, the refusals, and A's registration answered 202 (no certifier runs).
	p := runHost(t, bin, "-home", home, "-answer-wait", "2s")
	if out, err := exec.Command(bin, "create", "-home", home, obHandle, img).CombinedOutput(); err != nil || !strings.Contains(string(out), `"handle":"accounts"`) {
		t.Fatalf("create: %v %s", err, out)
	}
	_, port, _ := net.SplitHostPort(p.addr)
	origin := "http://" + obHandle + ".localhost:" + port
	out1 := obHarness(t, node, script, origin, modules, cfg("binary-1"))
	t.Logf("binary-1: %+v", out1)
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}

	// 2. The home in process: the facts the registration left; the certificate handed in.
	h, err := host.Start(context.Background(), host.Config{Home: home, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	q := func(name string) []obRow {
		var rows []obRow
		err := h.Pool().View(context.Background(), obHandle, func(c *pool.Call) error {
			r, err := c.Op("events", map[string]any{"name": name})
			if err != nil {
				return err
			}
			if r.Error != "" {
				t.Fatalf("events %s: %s", name, r.Error)
			}
			v, err := r.Value()
			if err != nil {
				return err
			}
			rows = obRows(t, v)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	for name, want := range map[string]int{"onboard/handle/alice": 1, "onboard/key/" + out1.A: 1, "onboard/issue": 1, "onboard/certificate/alice": 0, "onboard/certified": 0, "onboard/handle/id": 0} {
		if got := len(q(name)); got != want {
			t.Fatalf("after the binary: %s: %d facts, want %d", name, got, want)
		}
	}
	cert.h = h
	if n, err := cert.pass(context.Background()); err != nil || n != 1 {
		t.Fatalf("the certifier in process: %d handed in, %v", n, err)
	}
	if c := q("onboard/certificate/alice"); len(c) != 1 || len(q("onboard/certified")) != 1 {
		t.Fatalf("after the certifier: %d certificate facts", len(c))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := h.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	cancel()

	// 3. The binary again on the same home: resolve serves the certificate; the profile; search.
	p2 := runHost(t, bin, "-home", home)
	_, port2, _ := net.SplitHostPort(p2.addr)
	out2 := obHarness(t, node, script, "http://"+obHandle+".localhost:"+port2, modules, cfg("binary-2"))
	t.Logf("binary-2: %+v", out2)
	p2.cmd.Process.Signal(syscall.SIGTERM)
	if code := p2.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p2.log)
	}
	if out2.Resolved != q0Serial(t, home) {
		t.Fatalf("resolve served serial %s, not the issue's", out2.Resolved)
	}
}

// q0Serial: the one binding's serial in the home (opened read-only in process).
func q0Serial(t *testing.T, home string) string {
	t.Helper()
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
	var s string
	err = h.Pool().View(context.Background(), obHandle, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": "onboard/handle/alice", "latest": true})
		if err != nil {
			return err
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		rows := obRows(t, v)
		if len(rows) != 1 {
			return fmt.Errorf("%d rows", len(rows))
		}
		s, _ = rows[0].rec["serialNumber"].(string)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ------------------------------------------------------------------ the image and the clients
// (a copy of gohost/slice/onboard_test.go's: package main cannot import slice's test code)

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
	if err := os.Chmod(p, 0o644); err != nil {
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
	abs, err = filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// obClients: node and SKEIN_NODE_MODULES — or skip / fail.
func obClients(t *testing.T) (node, modules string) {
	t.Helper()
	modules = os.Getenv("SKEIN_NODE_MODULES")
	if modules == "" {
		t.Skipf("SKEIN_NODE_MODULES is not set: set it to a node_modules directory holding @bsv/sdk and @ipld/dag-cbor to run this test")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("SKEIN_NODE_MODULES=%s but no node on PATH: %v", modules, err)
	}
	for _, p := range []string{"@bsv/sdk", "@ipld/dag-cbor"} {
		if _, err := os.Stat(filepath.Join(modules, p, "package.json")); err != nil {
			t.Fatalf("SKEIN_NODE_MODULES=%s: no %s there: %v", modules, p, err)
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
// (a copy of gohost/slice/onboard_test.go's; see there. TEST CODE: it offers the `signed` record
// through the pool as gohost/deliver does, until gohost package H2's Front.ServeRecord is merged.)

const obHandleType = "XgCFdUfxEcI+3xtDjsIuSAjMl5EwzCUjsQc45ds1lC8="

type obCertifier struct {
	w      *wallet.CompletedProtoWallet
	pub    *ec.PublicKey
	hex    string
	h      *host.Host
	marker map[string]any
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
	return &obCertifier{w: w, pub: k.PubKey(), hex: hex.EncodeToString(k.PubKey().Compressed())}
}

// pass: every issue after the marker certified, in order; how many.
func (c *obCertifier) pass(ctx context.Context) (int, error) {
	q := map[string]any{"name": "onboard/issue", "limit": 16}
	if c.marker != nil {
		q["after"] = c.marker
	}
	var rows []any
	err := c.h.Pool().View(ctx, obHandle, func(call *pool.Call) error {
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
		if err := c.certify(ctx, row); err != nil {
			return n, fmt.Errorf("issue %v: %w", row["cid"], err)
		}
		c.marker = row["place"].(map[string]any)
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
	iw, err := c.h.Keys().Wallet(obHandle)
	if err != nil {
		return err
	}
	id, err := iw.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return err
	}
	return c.handIn(ctx, "/onboard/certified", body, id.PublicKey.Compressed())
}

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
	return c.h.Pool().Job(ctx, obHandle, func(wr *pool.Writer) error {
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
