package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

// NodeModulesEnv: a node_modules directory holding @bsv/sdk. Unset: the TypeScript test is SKIPPED,
// naming it; set but unusable (no node, no SDK, a failing client): it FAILS.
const NodeModulesEnv = "SKEIN_NODE_MODULES"

// signedHost: the binary built, run on a fresh home at a fixed port (so a restart keeps the origin),
// the node made, an overlay instance `ov`; ov's own origin http://ov.localhost:<port>.
type signedHost struct {
	bin, home, port, origin string
	p                       *proc
}

func startSigned(t *testing.T) *signedHost {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	chainDir, overlayDir := apptest.Chain(t), apptest.Overlay(t)
	s := &signedHost{bin: filepath.Join(t.TempDir(), "skein"), home: filepath.Join(t.TempDir(), "home")}
	build := exec.Command("go", "build", "-o", s.bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, s.port, _ = net.SplitHostPort(ln.Addr().String())
	ln.Close()
	s.origin = "http://ov.localhost:" + s.port
	s.p = runHost(t, s.bin, "-home", s.home, "-listen", "127.0.0.1:"+s.port, "-node-image", image(t, chainDir))
	t.Cleanup(func() { s.stop(t) })
	if out, err := exec.Command(s.bin, "create", "-home", s.home, "ov", image(t, overlayDir)).CombinedOutput(); err != nil || !strings.Contains(string(out), `"handle":"ov"`) {
		t.Fatalf("create: %v %s", err, out)
	}
	setUpDemoHTTP(t, s.p.addr, s.origin)
	return s
}

func (s *signedHost) stop(t *testing.T) {
	if s.p == nil {
		return
	}
	s.p.cmd.Process.Signal(syscall.SIGTERM)
	if code := s.p.wait(t); code != 0 {
		t.Errorf("skein run exited %d\n%s", code, s.p.log)
	}
	s.p = nil
}

func (s *signedHost) restart(t *testing.T) {
	s.stop(t)
	s.p = runHost(t, s.bin, "-home", s.home, "-listen", "127.0.0.1:"+s.port)
}

// goClient: go-sdk's own client, dialing the binary whatever the host name says; seen counts its
// handshakes and the 401s it was answered.
func goClient(addr string) (*authhttp.AuthFetch, *seen) {
	k, _ := ec.NewPrivateKey()
	w, _ := wallet.NewCompletedProtoWallet(k)
	tr := &seen{base: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}}}
	return authhttp.New(w, authhttp.WithHttpClientTransport(tr), authhttp.WithoutLogging()), tr
}

type seen struct {
	base                 http.RoundTripper
	mu                   sync.Mutex
	handshakes, unauthed int
}

func (s *seen) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := s.base.RoundTrip(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Path == "/.well-known/auth" {
		s.handshakes++
	}
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		s.unauthed++
	}
	return resp, err
}

func (s *seen) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handshakes, s.unauthed
}

// setUpDemoHTTP: the demo overlay instance at origin (its host name, e.g. http://ov.localhost:<port>;
// connections to addr) claimed by go-sdk's BRC-104 client and its demo topics and lookup registered
// by that client, now root (skein-overlay 0.29.0 serves only what root registered).
func setUpDemoHTTP(t *testing.T, addr, origin string) {
	t.Helper()
	setUpHTTP(t, addr, origin, apptest.DemoRegistrations)
}

// setUpHTTP: an overlay instance at origin (its host name; connections to addr) claimed by go-sdk's
// BRC-104 client (`/kernel/claim`), then regs registered by that client, now root.
func setUpHTTP(t *testing.T, addr, origin string, regs []apptest.Registration) {
	t.Helper()
	af, _ := goClient(addr)
	post := func(path string, body map[string]any) {
		b := dagcbor.MustEncode(body)
		st, ans, err := goFetch(t, af, "POST", origin+path, &authhttp.SimplifiedFetchRequestOptions{
			Headers: map[string]string{"content-type": "application/octet-stream"}, Body: b})
		if err != nil || st != 200 {
			t.Fatalf("set-up %s: %d %s %v", path, st, ans, err)
		}
	}
	post("/kernel/claim", map[string]any{})
	for _, r := range regs {
		post(r.Path, r.Body)
	}
}

func goFetch(t *testing.T, af *authhttp.AuthFetch, method, url string, o *authhttp.SimplifiedFetchRequestOptions) (int, string, error) {
	t.Helper()
	o.Method = method
	resp, err := af.Fetch(context.Background(), url, o)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

// THE BINARY, go-sdk's own client at ov's own host name: a signed GET and a signed JSON POST (kept
// away from go-sdk's framing cases: no escaped path, no empty JSON body), their signed replies
// verified by the client; after a restart the client meets the host's 401, shakes hands again once by
// itself (go-sdk v1.7.10) and is answered 200.
func TestBinaryGoClient(t *testing.T) {
	s := startSigned(t)
	af, sn := goClient(s.p.addr)
	st, body, err := goFetch(t, af, "GET", s.origin+"/overlay/listTopicManagers", &authhttp.SimplifiedFetchRequestOptions{})
	if err != nil || st != 200 || !strings.Contains(body, "tm_demo") {
		t.Fatalf("GET: %d %s %v", st, body, err)
	}
	st, body, err = goFetch(t, af, "POST", s.origin+"/overlay/lookup", &authhttp.SimplifiedFetchRequestOptions{
		Headers: map[string]string{"content-type": "application/json"}, Body: []byte(`{"service":"ls_demo","query":{}}`)})
	if err != nil || st >= 500 {
		t.Fatalf("POST: %d %s %v", st, body, err)
	}
	t.Logf("signed lookup: %d %s", st, body)
	s.restart(t)
	// go-sdk v1.7.10 ("[Auth] Re-handshake once when the server drops the session (#449)"): the
	// restarted host's unsigned 401 ERR_SESSION is the client's ErrServerLostSession; it shakes hands
	// again once by itself and is answered 200, as the TypeScript client is.
	h0, u0 := sn.counts()
	st, body, err = goFetch(t, af, "GET", s.origin+"/overlay/listTopicManagers", &authhttp.SimplifiedFetchRequestOptions{})
	if err != nil || st != 200 || !strings.Contains(body, "tm_demo") {
		t.Fatalf("go-sdk's client after the restart: %d %s %v", st, body, err)
	}
	if h, u := sn.counts(); h-h0 != 1 || u-u0 != 1 {
		t.Fatalf("go-sdk's client after the restart: %d handshakes, %d 401s (want 1, 1)", h-h0, u-u0)
	}
}

// THE BINARY, the stock TypeScript AuthFetch at http://ov.localhost:<port> (Node resolves
// *.localhost): a signed GET and a signed JSON POST; then the binary is restarted and the client's
// next request meets the host's 401, shakes hands again by itself and is answered 200.
func TestBinaryTSClient(t *testing.T) {
	dir := os.Getenv(NodeModulesEnv)
	if dir == "" {
		t.Skipf("%s is not set: set it to a node_modules directory holding @bsv/sdk to run this test", NodeModulesEnv)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("%s=%s but no node on PATH: %v", NodeModulesEnv, dir, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "@bsv", "sdk", "package.json")); err != nil {
		t.Fatalf("%s=%s: no @bsv/sdk there: %v", NodeModulesEnv, dir, err)
	}
	s := startSigned(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "authfetch.mjs"), s.origin, dir)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdout)
	next := func() map[string]any {
		if !lines.Scan() {
			cmd.Wait()
			t.Fatalf("the TypeScript client ended:\n%s", stderr.String())
		}
		var m map[string]any
		if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
			t.Fatalf("the TypeScript client said %q", lines.Text())
		}
		return m
	}
	one := next()
	if one["get"] != 200.0 || one["demo"] != true || one["post"].(float64) >= 500 || one["handshakes"] != 1.0 {
		t.Fatalf("phase 1: %v\n%s", one, stderr.String())
	}
	s.restart(t)
	io.WriteString(stdin, "go\n")
	two := next()
	if two["get"] != 200.0 || two["handshakes"] != 2.0 || two["saw401"] != true {
		t.Fatalf("after the restart: %v\n%s", two, stderr.String())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the TypeScript client: %v\n%s", err, stderr.String())
	}
}
