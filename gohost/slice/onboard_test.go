package slice

// The onboard app (skein-onboard `next`, event-first; onboard 0.8.0: the instance is the certifier,
// agent-env plans/accounts-next/plan-one-key.md) on the Go host: the whole host as host.Start makes it,
// the real kernel, an instance from an image installing onboard and the signer app with onboard's own
// image rows (apptest.Services), every request over real HTTP through
// @bsv/sdk as the page uses it (cmd/skein/testdata/onboard.mjs). Each registration issues its
// certificate in its own handler AS THE INSTANCE, the key work four signing threads through the signer
// app, each a step that asks the instance's wallet (kernel-app stage 8); the manifest names that key.
// Then the instance's event index: the bindings, keys, certificates (verified with go-sdk against the
// instance's identity key) and signing threads; no issue queue; nothing for a refusal.
//
// SKEIN_ONBOARD_DIR: a skein-onboard folder (etc/app.json, bin/onboard.wasm, zig-out/dist/onboard,
// image/etc/apps.json for its root rows). SKEIN_SIGNER_DIR: a skein-signer folder (etc/app.json,
// bin/signer.wasm). SKEIN_NODE_MODULES: a node_modules holding @bsv/sdk and @ipld/dag-cbor. Each unset:
// SKIPPED, naming it; set but unusable: FAILED.

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/certificates"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/tell"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

const obHandle = "accounts"

// obConfig: config.onboard for the test deployment.
var obConfig = map[string]any{"domain": "localhost", "origin": "http://accounts.localhost",
	"messagebox": "http://accounts.localhost/messagebox", "name": "test host"}

func onboardApp(t testing.TB) string { return apptest.App(t, apptest.OnboardEnv, "bin/onboard.wasm") }

func TestOnboard(t *testing.T) {
	onboardApp(t) // the variable named and the app's files there, or skip / fail
	apptest.Signer(t)
	node, modules := obClients(t)
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{app: onboardApp})
		// eve's certificate held back: once eve's binding is stated, the instance's commit turn is
		// held 3 s, so its signing threads' answers (each a commit) wait and no certificate is stated.
		eve := &obHold{handle: obHandle, fact: "onboard/handle/eve", for_: 3 * time.Second}
		e.cfg.Services = append(e.cfg.Services, eve.service())
		e.start()
		eve.h.Store(e.h)
		img := apptest.Services(t, filepath.Join(t.TempDir(), "img"), obConfig)
		if _, err := e.h.Maker().Create(context.Background(), obHandle, img); err != nil {
			t.Fatal(err)
		}
		e.madeHere(obHandle)
		identity := hex.EncodeToString(e.identity(obHandle)) // the certifier: the instance's own key
		_, port, err := net.SplitHostPort(strings.TrimPrefix(e.base, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		a, _ := ec.NewPrivateKey()
		out := obHarness(t, node, filepath.Join("..", "cmd", "skein", "testdata", "onboard.mjs"), "http://"+obHandle+".localhost:"+port, modules,
			map[string]any{"mode": "full", "identity": identity, "a": a.Hex()})
		if err := eve.wait(); err != nil {
			t.Fatalf("eve's hold: %v", err)
		}
		t.Logf("harness: %+v", out)
		// A refusal at the check writes nothing: the log holds one entry per registration answered 200
		// (4 of alice, carol, eve) and none for the refusals (taken, a second handle, reserved, a bad
		// signature, another key, unsigned, carol taken).
		regs := 0
		for _, x := range e.entriesAfter(obHandle, -1) {
			link, isLink := x.door()["row"].(cid.Cid) // a link to the row's block
			if !isLink {
				continue
			}
			var row map[string]any
			e.view(obHandle, func(c *pool.Call, ok func(kernel.Reply, error) any) {
				row, _ = ok(c.Op("get", link)).(map[string]any)
			})
			if row["path"] == "/account/register" {
				regs++
			}
		}
		if regs != 6 {
			t.Fatalf("%d registration entries in the log, want 6", regs)
		}
		q := func(q map[string]any) []obRow {
			var rows []obRow
			e.view(obHandle, func(c *pool.Call, ok func(kernel.Reply, error) any) {
				rows = obRows(t, ok(c.Op("events", q)))
			})
			return rows
		}
		obCheckFull(t, out, identity, q)
		// Alice's four certificates: her keyring opens each holder's copy (her key is the harness's `a`).
		for _, c := range q(map[string]any{"name": "onboard/certificate/alice"}) {
			for _, b := range q(map[string]any{"name": "onboard/handle/alice"}) {
				if b.rec["serialNumber"] == c.rec["serialNumber"] {
					obKeyring(t, b, c, identity, a)
				}
			}
		}
		if got := e.signingThreads(obHandle); got != 24 {
			t.Fatalf("%d signing threads, want 24 (four per certificate)", got)
		}
	})
}

// signingThreads: h's signing threads (kernel-app stage 8): the threads of its steps whose opening holds
// the frame it signs (`sign`) — each a thread of one step, kernel.sign, that asked the wallet.
func (e *env) signingThreads(h string) int {
	e.t.Helper()
	n := 0
	e.view(h, func(c *pool.Call, ok func(kernel.Reply, error) any) {
		seen := map[cid.Cid]bool{}
		for _, x := range ok(c.Op("events", map[string]any{"name": "kernel/step"})).([]any) {
			th, _ := x.(map[string]any)["record"].(map[string]any)["thread"].(cid.Cid)
			if seen[th] {
				continue
			}
			seen[th] = true
			if r, err := c.Op("get", th); err == nil && r.Error == "" {
				if v, err := r.Value(); err == nil {
					if o, _ := v.(map[string]any); o["sign"] != nil {
						n++
					}
				}
			}
		}
	})
	return n
}

// obHold: once fact is saved on handle (the first time), handle's commit turn held for for_ (a pool
// Job, after any queued before it), and while held the fact's certificate checked not stated. Its live
// service (host.Config.Services) only starts it.
type obHold struct {
	handle, fact string
	for_         time.Duration
	h            atomic.Pointer[host.Host]
	once         sync.Once
	wg           sync.WaitGroup
	mu           sync.Mutex
	err          error
	held         bool
}

func (o *obHold) service() tell.Service {
	return tell.Service{Name: "obhold", Patterns: []tell.Pattern{{Source: o.handle, Prefix: o.fact}}, Handle: func(w *tell.Work) {
		for _, f := range w.Facts {
			if f.Name == o.fact {
				o.once.Do(func() {
					o.wg.Add(1)
					go o.hold()
				})
			}
		}
		w.Done()
	}}
}

func (o *obHold) hold() {
	defer o.wg.Done()
	h := o.h.Load()
	cert := "onboard/certificate/" + strings.TrimPrefix(o.fact, "onboard/handle/")
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- h.Pool().Job(context.Background(), o.handle, func(*pool.Writer) error {
			close(entered)
			<-release
			return nil
		})
	}()
	fail := func(err error) {
		o.mu.Lock()
		if o.err == nil {
			o.err = err
		}
		o.mu.Unlock()
	}
	select {
	case <-entered:
	case err := <-done:
		fail(err)
		return
	}
	// Held: a view (no turn) reads the certificate facts: none stated yet.
	var n int
	err := h.Pool().View(context.Background(), o.handle, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": cert})
		if err != nil {
			return err
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		n = len(v.([]any))
		return nil
	})
	if err == nil && n != 0 {
		err = errors.New(cert + " was stated before the hold: the certificate was not held back")
	}
	if err != nil {
		fail(err)
	}
	time.Sleep(o.for_)
	close(release)
	if err := <-done; err != nil {
		fail(err)
	}
	o.mu.Lock()
	o.held = true
	o.mu.Unlock()
}

// wait: the hold over; its error, or an error when it never ran.
func (o *obHold) wait() error {
	o.wg.Wait()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err == nil && !o.held {
		return errors.New(o.fact + " was never saved: nothing was held")
	}
	return o.err
}

// obCheckFull: the instance's event index after the full run; identity the instance's identity key.
func obCheckFull(t testing.TB, out obOut, identity string, q func(map[string]any) []obRow) {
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
			t.Fatalf("binding %s: serial %q was not answered (%v)", r.at, s, out.Alice)
		}
		obSerial(t, r)
		if hex.EncodeToString(r.rec["subject"].([]byte)) != out.A || r.rec["domain"] != "localhost" || !strings.HasSuffix(r.rec["messagebox"].(string), "/messagebox") {
			t.Fatalf("binding %s: %v", r.at, r.rec)
		}
	}
	if k := n("onboard/key/" + out.A); len(k) != 1 || k[0].rec["handle"] != "alice" {
		t.Fatalf("A's key facts: %v", k)
	}
	for name, want := range map[string]int{
		"onboard/certificate/alice": 4, "onboard/handle/bob": 0, "onboard/handle/id": 0,
		"onboard/handle/carol": 1, "onboard/certificate/carol": 1, "onboard/handle/eve": 1, "onboard/certificate/eve": 1,
		"onboard/profile/alice": 1, "onboard/profile/nobody": 0, "onboard/key/" + out.B: 0,
		// No issue queue: each certificate is stated in its registration's own step.
		"onboard/issue": 0, "onboard/certified": 0,
	} {
		if got := len(n(name)); got != want {
			t.Fatalf("%s: %d facts, want %d", name, got, want)
		}
	}
	if b := n("onboard/handle/carol"); len(b) != 1 || hex.EncodeToString(b[0].rec["subject"].([]byte)) != out.C || out.Carol != out.C {
		t.Fatalf("carol: %d bindings, the harness's %s (C %s)", len(b), out.Carol, out.C)
	}
	// Every certificate fact against its binding: issued by the instance (both copies verify, its key the
	// certifier); six of them, each with its four signing threads.
	certs := q(map[string]any{"prefix": "onboard/certificate/"})
	if len(certs) != 6 {
		t.Fatalf("%d certificate facts, want 6", len(certs))
	}
	for _, c := range certs {
		handle, _ := c.rec["handle"].(string)
		var binding *obRow
		for _, b := range n("onboard/handle/" + handle) {
			if b.rec["serialNumber"] == c.rec["serialNumber"] {
				binding = &b
			}
		}
		if binding == nil {
			t.Fatalf("certificate fact %s: serial %v is no binding of its handle", c.at, c.rec["serialNumber"])
		}
		obIssued(t, *binding, c, identity, hex.EncodeToString(binding.rec["subject"].([]byte)))
	}
}

// obSerial: a binding's serial is 32 bytes (drawn from its start's randomness), base64; the binding
// names no request (the log ties each fact to the entry that stated it).
func obSerial(t testing.TB, r obRow) {
	t.Helper()
	if _, ok := r.rec["request"]; ok {
		t.Fatalf("binding %s names a request: %v", r.at, r.rec)
	}
	s, _ := r.rec["serialNumber"].(string)
	if b, err := base64.StdEncoding.DecodeString(s); err != nil || len(b) != 32 {
		t.Fatalf("binding %s: serial %q is not 32 bytes base64 (%v)", r.at, s, err)
	}
}

// ------------------------------------------------------------------ the clients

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
// are the plaintext handle and domain. (cmd/skein/onboard_test.go has a copy: package main cannot
// import this package's test code.)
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

// obKeyring: the holder's keyring of a certificate fact opens its fields for the subject (plan-ka-signer:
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
