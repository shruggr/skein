package main

// The 1sat-accounts page app (1sat-accounts `next`, P1; skein-sdk `next-F1`'s files.serve reading
// next's `row` and `path`; agent-env plans/accounts-next/wp/FP-plan.md section 3) on the BUILT `skein`
// binary: an instance made from an image installing only the page app, with the app's own root row
// (`/`, prefix, root www) and, for this test, one exact row. The page and the files below it with
// their content types, the fixed /account/status unsigned and signed (@bsv/sdk AuthFetch, as
// released Yours fetches it), a missing path, the relative 301 under a host name and under
// /@<handle>, the app's own row /accounts, the exact row, HEAD and another method. The one file not
// served as it is: /manifest.json, answered as the page's file with `metanet.trust.publicKey` set to the
// instance's own identity key (its card's `identity`; accounts 0.8.0, plan-one-key: nothing key-derived
// at image assembly), the file otherwise unchanged; its ETag the file's blob.
//
// SKEIN_ACCOUNTS_DIR: a 1sat-accounts folder with zig-out/dist/accounts (bun run build, then zig
// build dist) and image/etc/apps.json. SKEIN_NODE_MODULES: a node_modules holding @bsv/sdk (and
// @ipld/dag-cbor, as the onboard proof asks). Each unset: SKIPPED; set but unusable: FAILED.

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

const (
	accountsEnv    = "SKEIN_ACCOUNTS_DIR"
	accountsHandle = "accounts"
)

func TestBinaryAccountsPage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	apptest.App(t, accountsEnv, "bin/accounts.wasm") // the variable named and the app's files there, or skip / fail
	appRoot := os.Getenv(accountsEnv)
	dist := filepath.Join(appRoot, "zig-out", "dist", "accounts")
	for _, f := range []string{"etc/app.json", "bin/accounts.wasm", "www/index.html", "www/app.js", "www/style.css", "www/manifest.json", "www/account/status"} {
		if info, err := os.Stat(filepath.Join(dist, f)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s=%s: no zig-out/dist/accounts/%s (run `bun run build` with the ACCOUNTS_* settings, then `zig build dist` there): %v", accountsEnv, appRoot, f, err)
		}
	}
	routes := acRootRoutes(t, appRoot)
	node, modules := obClients(t)

	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	app := filepath.Join(t.TempDir(), "accounts")
	if err := os.CopyFS(app, os.DirFS(dist)); err != nil {
		t.Fatal(err)
	}
	// The test's own exact row: one file at one path (files.serve's exact-row case).
	exact := map[string]any{"kind": "read", "path": "/status.json", "role": "anyone", "handler": "accounts.get", "root": "www/account/status"}
	img := apptest.Image(t, filepath.Join(t.TempDir(), "img"), append(routes, exact), app)
	home := filepath.Join(t.TempDir(), "home")

	p := runHost(t, bin, "-home", home, "-network", "regtest", "-image", accountsHandle+"="+img)
	defer func() {
		p.cmd.Process.Signal(syscall.SIGTERM)
		if code := p.wait(t); code != 0 {
			t.Errorf("exit %d\n%s", code, p.log)
		}
	}()
	hostCreate(t, p.addr, accountsHandle, accountsHandle)
	identity := cardIdentity(t, p.addr, accountsHandle)
	_, port, _ := net.SplitHostPort(p.addr)
	byName := "http://" + accountsHandle + ".localhost:" + port  // the instance by its host name
	byPath := "http://127.0.0.1:" + port + "/@" + accountsHandle // the instance through /@<handle>

	// Every request dials the binary; the Host is the URL's. Redirects are not followed.
	c := &http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, p.addr)
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	file := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(app, "www", filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	type answer struct {
		status int
		h      http.Header
		body   []byte
	}
	do := func(method, u string, hs map[string]string) answer {
		t.Helper()
		req, err := http.NewRequest(method, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hs {
			req.Header.Set(k, v)
		}
		r, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, u, err)
		}
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		return answer{r.StatusCode, r.Header, b}
	}
	// fileHeaders: a file's answer's headers — its ETag the blob's CID of the file, no-cache, any origin.
	fileHeaders := func(u string, a answer, want []byte) {
		t.Helper()
		if et := a.h.Get("Etag"); et != `"`+gitBlobCID(want)+`"` {
			t.Fatalf("GET %s: ETag %s, want the blob's CID %s", u, et, gitBlobCID(want))
		}
		if a.h.Get("Cache-Control") != "no-cache" || a.h.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("GET %s: Cache-Control %q, Access-Control-Allow-Origin %q", u, a.h.Get("Cache-Control"), a.h.Get("Access-Control-Allow-Origin"))
		}
	}
	serves := func(u, name, ctype string) answer {
		t.Helper()
		a := do("GET", u, nil)
		want := file(name)
		if a.status != 200 || a.h.Get("Content-Type") != ctype || !bytes.Equal(a.body, want) {
			t.Fatalf("GET %s: %d %q, %d bytes; want 200 %q, the %d bytes of www/%s", u, a.status, a.h.Get("Content-Type"), len(a.body), ctype, len(want), name)
		}
		fileHeaders(u, a, want)
		return a
	}
	const html, css, js, jsonType, octet = "text/html; charset=utf-8", "text/css; charset=utf-8", "text/javascript; charset=utf-8", "application/json", "application/octet-stream"

	// 1. GET / serves the page; files below it with their content types.
	index := serves(byName+"/", "index.html", html)
	serves(byName+"/style.css", "style.css", css)
	appJS := serves(byName+"/app.js", "app.js", js)
	// The manifest: the page's file with exactly metanet.trust.publicKey set to the instance's identity.
	{
		u := byName + "/manifest.json"
		a := do("GET", u, nil)
		want := file("manifest.json")
		if a.status != 200 || a.h.Get("Content-Type") != jsonType {
			t.Fatalf("GET %s: %d %q; want 200 %q", u, a.status, a.h.Get("Content-Type"), jsonType)
		}
		fileHeaders(u, a, want)
		var got, filled map[string]any
		if err := json.Unmarshal(a.body, &got); err != nil {
			t.Fatalf("GET %s: not JSON: %v\n%s", u, err, a.body)
		}
		if err := json.Unmarshal(want, &filled); err != nil {
			t.Fatalf("www/manifest.json: %v", err)
		}
		mt, _ := filled["metanet"].(map[string]any)
		if mt == nil {
			mt = map[string]any{}
			filled["metanet"] = mt
		}
		trust, _ := mt["trust"].(map[string]any)
		if trust == nil {
			trust = map[string]any{}
			mt["trust"] = trust
		}
		trust["publicKey"] = identity
		if !reflect.DeepEqual(got, filled) {
			g, _ := json.Marshal(got)
			f, _ := json.Marshal(filled)
			t.Fatalf("GET %s: %s\nwant www/manifest.json with metanet.trust.publicKey the instance's identity %s:\n%s", u, g, identity, f)
		}
	}

	// 2. /account/status unsigned: the fixed file, JSON.
	st := serves(byName+"/account/status", "account/status", octet)
	var status map[string]any
	if err := json.Unmarshal(st.body, &status); err != nil || status["accountsEnabled"] != true {
		t.Fatalf("/account/status: %v %v", err, status)
	}

	// 3. Signed: AuthFetch (node), /account/status and /, answered and signed by the instance. (The
	//    Response AuthFetch hands back carries only the headers BRC-104 signs — no Content-Type; the
	//    unsigned answers above show the host's.)
	signed := acHarness(t, node, filepath.Join("testdata", "accounts.mjs"), byName, modules)
	for name, x := range map[string]struct {
		got  acSigned
		want []byte
	}{"account/status": {signed.Status, file("account/status")}, "index.html": {signed.Index, file("index.html")}} {
		body, err := base64.StdEncoding.DecodeString(x.got.Body)
		if err != nil || x.got.Status != 200 || !bytes.Equal(body, x.want) {
			t.Fatalf("signed GET %s: %d, %d bytes (%v); want 200, %d bytes", name, x.got.Status, len(body), err, len(x.want))
		}
		if !identityHex.MatchString(x.got.Signer) {
			t.Fatalf("signed GET %s: signed by %q", name, x.got.Signer)
		}
	}
	t.Logf("signed answers through AuthFetch: Content-Type %q (status), %q (index)", signed.Status.Type, signed.Index.Type)
	var parsed map[string]any
	if b, _ := base64.StdEncoding.DecodeString(signed.Status.Body); json.Unmarshal(b, &parsed) != nil || parsed["accountsEnabled"] != true {
		t.Fatalf("signed /account/status does not parse as the status: %v", parsed)
	}

	// 4. A missing path, and a file named as a directory: 404.
	for _, u := range []string{byName + "/nope", byName + "/account/status/x", byName + "/accountsx"} {
		if a := do("GET", u, nil); a.status != 404 || a.h.Get("Content-Type") != "text/plain; charset=utf-8" || string(a.body) != "not found\n" {
			t.Fatalf("GET %s: %d %q %q, want 404 not found", u, a.status, a.h.Get("Content-Type"), a.body)
		}
	}

	// 5. A directory named without its `/`: 301 to a RELATIVE Location, right under a host name and
	//    under /@<handle> alike. Followed, the index (or 404 where the directory has none).
	follow := func(u, wantLoc string, wantStatus int) answer {
		t.Helper()
		a := do("GET", u, nil)
		loc := a.h.Get("Location")
		if a.status != 301 || loc != wantLoc {
			t.Fatalf("GET %s: %d Location %q, want 301 %q", u, a.status, loc, wantLoc)
		}
		base, err := url.Parse(u)
		if err != nil {
			t.Fatal(err)
		}
		next, err := base.Parse(loc) // RFC 3986 reference resolution against the request's URL
		if err != nil {
			t.Fatal(err)
		}
		b := do("GET", next.String(), nil)
		if b.status != wantStatus {
			t.Fatalf("GET %s (from %s): %d, want %d", next, u, b.status, wantStatus)
		}
		if want := strings.TrimSuffix(base.Path, "/") + "/"; next.Path != want {
			t.Fatalf("%s's Location resolves to %s, want %s", u, next.Path, want)
		}
		return b
	}
	follow(byName+"/account", "account/", 404) // www/account holds no index.html
	follow(byPath+"/account", "account/", 404)
	follow(byName+"/account?x=1", "account/?x=1", 404)
	if b := follow(byName+"/accounts", "accounts/", 200); !bytes.Equal(b.body, index.body) { // the app's own row
		t.Fatalf("/accounts/ is not the page")
	}
	if b := follow(byPath+"/accounts", "accounts/", 200); !bytes.Equal(b.body, index.body) {
		t.Fatalf("/@accounts/accounts/ is not the page")
	}

	// 6. The app's row /accounts serves the same files; through /@<handle> too.
	serves(byName+"/accounts/", "index.html", html)
	serves(byName+"/accounts/app.js", "app.js", js)
	serves(byPath+"/", "index.html", html)
	serves(byPath+"/style.css", "style.css", css)
	serves(byPath+"/accounts/style.css", "style.css", css)
	serves(byPath+"/account/status", "account/status", octet)

	// 7. The exact row: its one file.
	if a := do("GET", byName+"/status.json", nil); a.status != 200 || !bytes.Equal(a.body, file("account/status")) || a.h.Get("Content-Type") != octet {
		t.Fatalf("GET /status.json (the exact row): %d %q %d bytes", a.status, a.h.Get("Content-Type"), len(a.body))
	}

	// 8. HEAD: 200, no body; any other method: 405.
	if a := do("HEAD", byName+"/", nil); a.status != 200 || len(a.body) != 0 || a.h.Get("Content-Type") != html {
		t.Fatalf("HEAD /: %d %q %d bytes", a.status, a.h.Get("Content-Type"), len(a.body))
	}
	if a := do("POST", byName+"/", nil); a.status != 405 || a.h.Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST /: %d Allow %q", a.status, a.h.Get("Allow"))
	}

	// A finding, not an expectation (FP-plan B2, ruled: accepted for now): the kernel keeps only the
	// headers a request signs, so If-None-Match never reaches files.serve and a revalidation is a 200
	// with the whole body.
	re := do("GET", byName+"/app.js", map[string]string{"If-None-Match": appJS.h.Get("Etag")})
	t.Logf("B2: GET /app.js with If-None-Match = its ETag: %d, %d bytes (app.js is %d bytes)", re.status, len(re.body), len(appJS.body))
}

var identityHex = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)

// gitBlobCID: the CID files.serve's ETag names — git-raw, sha1 of the git blob object.
func gitBlobCID(b []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	m, _ := mh.Encode(h.Sum(nil), mh.SHA1)
	return cid.NewCidV1(cid.GitRaw, m).String()
}

// acRootRoutes: the root rows of the app folder's own image (image/etc/apps.json `routes`).
func acRootRoutes(t testing.TB, dir string) []any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "image", "etc", "apps.json"))
	if err != nil {
		t.Fatalf("%s=%s: image/etc/apps.json: %v", accountsEnv, dir, err)
	}
	var v struct{ Routes []any }
	if err := json.Unmarshal(b, &v); err != nil || len(v.Routes) == 0 {
		t.Fatalf("%s=%s: image/etc/apps.json has no routes (%v)", accountsEnv, dir, err)
	}
	return v.Routes
}

type acSigned struct {
	Status     int
	Type, Body string
	Signer     string
}

// acHarness: accounts.mjs against origin; its JSON line.
func acHarness(t testing.TB, node, script, origin, modules string) struct{ Status, Index acSigned } {
	t.Helper()
	cmd := exec.Command(node, script, origin, modules)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("the harness: %v\n%s", err, stderr.String())
	}
	var out struct{ Status, Index acSigned }
	if err := json.Unmarshal(stdout, &out); err != nil {
		t.Fatalf("the harness said %q: %v\n%s", stdout, err, stderr.String())
	}
	return out
}
