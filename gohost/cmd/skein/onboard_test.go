package main

// The onboard app (skein-onboard `next`, event-first; onboard 0.8.0: the instance is the certifier,
// agent-env plans/accounts-next/plan-one-key.md) on the BUILT `skein` binary, as TestBinaryMessagebox
// runs the messagebox. The image installs onboard and the signer app with onboard's own image rows
// (apptest.Services). The registration issues the certificate in its own handler, AS THE INSTANCE: its
// key work is four signing threads through the signer app, each a step that asks the binary's host's
// wallet for the instance's key (kernel-app stage 8); the answer is the holder's copy (200). The manifest's key is
// the instance's identity key (its card's `identity`). The binary is then stopped and its home opened in
// process: the binding, the key's fact, the certificate fact (its certifier the instance's key, verified
// with go-sdk), the four signing threads, and no issue queue. The binary started again on
// the same home answers resolve with that certificate, a profile, search.
//
// SKEIN_ONBOARD_DIR: a skein-onboard folder with zig-out/dist/onboard (zig build dist) and
// image/etc/apps.json. SKEIN_SIGNER_DIR: a skein-signer folder (etc/app.json, bin/signer.wasm).
// SKEIN_NODE_MODULES: a node_modules holding @bsv/sdk and @ipld/dag-cbor. Each unset: SKIPPED; set but
// unusable: FAILED.

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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

	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

const obHandle = "accounts"

// obConfig: config.onboard for the test deployment.
var obConfig = map[string]any{"domain": "localhost", "origin": "http://accounts.localhost",
	"messagebox": "http://accounts.localhost/messagebox", "name": "test host"}

func TestBinaryOnboard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	img := apptest.Services(t, filepath.Join(t.TempDir(), "img"), obConfig) // the variables named and the apps there, or skip / fail
	node, modules := obClients(t)
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	home := filepath.Join(t.TempDir(), "home")
	a, _ := ec.NewPrivateKey()
	script := filepath.Join("testdata", "onboard.mjs")

	// 1. The binary: the reads, the refusals, and A's registration answered 200 with its certificate,
	// issued by the instance.
	p := runHost(t, bin, "-home", home, "-network", "regtest", "-image", obHandle+"="+img)
	hostCreate(t, p.addr, obHandle, obHandle)
	identity := cardIdentity(t, p.addr, obHandle)
	cfg := func(mode string) map[string]any {
		return map[string]any{"mode": mode, "identity": identity, "a": a.Hex()}
	}
	_, port, _ := net.SplitHostPort(p.addr)
	out1 := obHarness(t, node, script, "http://"+obHandle+".localhost:"+port, modules, cfg("binary-1"))
	t.Logf("binary-1: %+v", out1)
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}
	if len(out1.Alice) != 1 {
		t.Fatalf("binary-1 answered %d serials for alice, want 1", len(out1.Alice))
	}

	// 2. The home in process: the facts the registration stated, in its own steps.
	h, err := host.Start(context.Background(), host.Config{Home: home, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	q := func(query map[string]any) []obRow {
		var rows []obRow
		err := h.Pool().View(context.Background(), obHandle, func(c *pool.Call) error {
			r, err := c.Op("events", query)
			if err != nil {
				return err
			}
			if r.Error != "" {
				t.Fatalf("events %v: %s", query, r.Error)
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
	n := func(name string) []obRow { return q(map[string]any{"name": name}) }
	for name, want := range map[string]int{"onboard/handle/alice": 1, "onboard/key/" + out1.A: 1, "onboard/certificate/alice": 1,
		"onboard/issue": 0, "onboard/certified": 0, "onboard/handle/id": 0} {
		if got := len(n(name)); got != want {
			t.Fatalf("after the binary: %s: %d facts, want %d", name, got, want)
		}
	}
	// The signing threads: the threads of its steps whose opening holds the frame it signs (`sign`).
	signing := 0
	seen := map[cid.Cid]bool{}
	steps := q(map[string]any{"name": "kernel/step"})
	if err := h.Pool().View(context.Background(), obHandle, func(c *pool.Call) error {
		for _, s := range steps {
			th, _ := s.rec["thread"].(cid.Cid)
			if seen[th] {
				continue
			}
			seen[th] = true
			if r, err := c.Op("get", th); err == nil && r.Error == "" {
				if v, err := r.Value(); err == nil {
					if o, _ := v.(map[string]any); o["sign"] != nil {
						signing++
					}
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if signing != 4 {
		t.Fatalf("after the binary: %d signing threads, want 4 (one certificate)", signing)
	}
	obIssued(t, n("onboard/handle/alice")[0], n("onboard/certificate/alice")[0], identity, out1.A)
	obKeyring(t, n("onboard/handle/alice")[0], n("onboard/certificate/alice")[0], identity, a)
	if s := n("onboard/handle/alice")[0].rec["serialNumber"]; s != out1.Alice[0] {
		t.Fatalf("the binding's serial %v, answered %s", s, out1.Alice[0])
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
	if out2.Resolved != out1.Alice[0] {
		t.Fatalf("resolve served serial %s, not the one issued %s", out2.Resolved, out1.Alice[0])
	}
}

// cardIdentity: the instance's identity key (hex), its card's `identity` (GET /@<handle>/.well-known/skein).
func cardIdentity(t *testing.T, addr, handle string) string {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/@" + handle + "/.well-known/skein")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var card struct{ Identity string }
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil || resp.StatusCode != 200 || !identityHex.MatchString(card.Identity) {
		t.Fatalf("the card of %s: %d %v %+v", handle, resp.StatusCode, err, card)
	}
	return card.Identity
}

// ------------------------------------------------------------------ the clients
// (a copy of gohost/slice/onboard_test.go's: package main cannot import slice's test code)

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
	Resolved            string
	Unsigned            int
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
// (a copy of gohost/slice/onboard_test.go's)

type obRow struct {
	name    string
	tick, i int64
	at      string // the version, "<tick>.<i>" (rows carry no cid since format 27)
	rec     map[string]any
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
		p := m["version"].(map[string]any)
		rec, _ := m["record"].(map[string]any)
		tick, i := p["tick"].(int64), p["i"].(int64)
		out = append(out, obRow{name: m["name"].(string), tick: tick, i: i, at: fmt.Sprintf("%d.%d", tick, i), rec: rec})
	}
	return out
}

// obIssued: a certificate fact as the app states it, against its binding: the same handle, subject and
// serial (the serial links them; the fact names no binding, E9); both copies (the resolver's, the holder's) verify with go-sdk,
// their certifier the instance's identity key and their subject the registrant; the resolver's fields
// are the plaintext handle and domain.
func obIssued(t testing.TB, binding, cert obRow, identity, subject string) {
	t.Helper()
	b, c := binding.rec, cert.rec
	if _, named := c["binding"]; named || c["serialNumber"] != b["serialNumber"] || c["handle"] != b["handle"] || hex.EncodeToString(c["subject"].([]byte)) != subject {
		t.Fatalf("certificate fact %s: %v; the binding %s: %v", cert.at, c, binding.at, b)
	}
	holder, _ := c["holder"].(map[string]any)
	if holder["keyringForSubject"] == nil {
		t.Fatalf("certificate fact %s: no keyring for the subject: %v", cert.at, c)
	}
	for name, v := range map[string]any{"the resolver's copy": c["certificate"], "the holder's copy": holder["certificate"]} {
		x := obCertificate(t, v)
		if err := x.Verify(context.Background()); err != nil {
			t.Fatalf("certificate fact %s: go-sdk: %s does not verify: %v", cert.at, name, err)
		}
		if got := hex.EncodeToString(x.Certifier.Compressed()); got != identity {
			t.Fatalf("certificate fact %s: %s: certifier %s, the instance's identity %s", cert.at, name, got, identity)
		}
		if got := hex.EncodeToString(x.Subject.Compressed()); got != subject || string(x.SerialNumber) != b["serialNumber"] {
			t.Fatalf("certificate fact %s: %s: subject %s serial %s", cert.at, name, got, x.SerialNumber)
		}
		if name == "the resolver's copy" {
			for k, want := range map[wallet.CertificateFieldNameUnder50Bytes]any{"handle": b["handle"], "domain": b["domain"]} {
				if got, err := base64.StdEncoding.DecodeString(string(x.Fields[k])); err != nil || string(got) != want {
					t.Fatalf("certificate fact %s: the resolver's %s %q %v, want %v", cert.at, k, got, err, want)
				}
			}
		}
	}
}

// obKeyring (a copy of slice/onboard_test.go's): the holder's keyring of a certificate fact opens its fields for the subject (plan-ka-signer:
// the two field keys are encrypts by the instance's signer, each IV from its signing step's own draw):
// go-sdk, as the subject (key subjectKey), decrypts each field key under [2, "certificate field
// encryption"], key ID the field's name, the instance as counterparty, and with them the holder's
// copy's fields — the plaintext handle and domain of the binding.
func obKeyring(t testing.TB, binding, cert obRow, identity string, subjectKey *ec.PrivateKey) {
	t.Helper()
	holder, _ := cert.rec["holder"].(map[string]any)
	ring, _ := holder["keyringForSubject"].(map[string]any)
	keyring := map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{}
	for k, v := range ring {
		s, _ := v.(string)
		keyring[wallet.CertificateFieldNameUnder50Bytes(k)] = wallet.StringBase64(s)
	}
	inst, err := ec.PublicKeyFromString(identity)
	if err != nil {
		t.Fatal(err)
	}
	sw, err := wallet.NewCompletedProtoWallet(subjectKey)
	if err != nil {
		t.Fatal(err)
	}
	x := obCertificate(t, holder["certificate"])
	got, err := certificates.DecryptFields(context.Background(), sw, keyring, x.Fields, wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: inst}, false, "")
	if err != nil {
		t.Fatalf("certificate fact %s: the subject cannot open the holder's copy: %v", cert.at, err)
	}
	if len(got) != 2 || got["handle"] != binding.rec["handle"] || got["domain"] != binding.rec["domain"] {
		t.Fatalf("certificate fact %s: the holder's fields %v, the binding %v", cert.at, got, binding.rec)
	}
}

// obCertificate: a certificate as the app keeps it ({type, serialNumber, subject, certifier,
// revocationOutpoint, fields, signature}; the keys and the signature hex) as go-sdk's.
func obCertificate(t testing.TB, v any) *certificates.Certificate {
	t.Helper()
	m, _ := v.(map[string]any)
	str := func(k string) string {
		s, ok := m[k].(string)
		if !ok {
			t.Fatalf("certificate: no %s in %v", k, m)
		}
		return s
	}
	subject, err := ec.PublicKeyFromString(str("subject"))
	if err != nil {
		t.Fatal(err)
	}
	certifier, err := ec.PublicKeyFromString(str("certifier"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := transaction.OutpointFromString(str("revocationOutpoint"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err := hex.DecodeString(str("signature"))
	if err != nil {
		t.Fatal(err)
	}
	fields := map[wallet.CertificateFieldNameUnder50Bytes]wallet.StringBase64{}
	fs, _ := m["fields"].(map[string]any)
	for k, x := range fs {
		fields[wallet.CertificateFieldNameUnder50Bytes(k)] = wallet.StringBase64(x.(string))
	}
	return certificates.NewCertificate(wallet.StringBase64(str("type")), wallet.StringBase64(str("serialNumber")), *subject, *certifier, out, fields, sig)
}
