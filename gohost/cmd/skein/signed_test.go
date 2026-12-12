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

// signedHost: the binary built, run on a fresh home at a fixed port (so a restart keeps the origin);
// the host instance's own origin http://host.localhost:<port> — its rows are skein's own handled rows
// (the claim; /host/instances, root's).
type signedHost struct {
	bin, home, port, origin string
	p                       *proc
}

func startSigned(t *testing.T) *signedHost {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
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
	s.origin = "http://host.localhost:" + s.port
	s.p = runHost(t, s.bin, "-home", s.home, "-network", "regtest", "-listen", "127.0.0.1:"+s.port)
	t.Cleanup(func() { s.stop(t) })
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

// restart: a NEW process over the same home, at the same address.
func (s *signedHost) restart(t *testing.T) {
	s.stop(t)
	s.p = runHost(t, s.bin, "-home", s.home, "-listen", "127.0.0.1:"+s.port)
}

// remake: the home made again (a new master key, new instances) at the same address: the same origin
// names a new host instance.
func (s *signedHost) remake(t *testing.T) {
	s.stop(t)
	if err := os.RemoveAll(s.home); err != nil {
		t.Fatal(err)
	}
	s.p = runHost(t, s.bin, "-home", s.home, "-network", "regtest", "-listen", "127.0.0.1:"+s.port)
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

// setUpDemoHTTP: the demo overlay instance at origin (its host name, e.g. http://ov.localhost:<port>)
// gets its demo topics and lookup registered by af, its root (the key that signed its create;
// skein-overlay 0.29.0 serves only what root registered).
func setUpDemoHTTP(t *testing.T, af *authhttp.AuthFetch, origin string) {
	t.Helper()
	setUpHTTP(t, af, origin, apptest.DemoRegistrations)
}

// setUpHTTP: regs registered at the overlay instance at origin (its host name) by af, its root (the
// key that signed its create to the host instance).
func setUpHTTP(t *testing.T, af *authhttp.AuthFetch, origin string, regs []apptest.Registration) {
	t.Helper()
	post := func(path string, body map[string]any) {
		b := dagcbor.MustEncode(body)
		st, ans, err := goFetch(t, af, "POST", origin+path, &authhttp.SimplifiedFetchRequestOptions{
			Headers: map[string]string{"content-type": "application/octet-stream"}, Body: b})
		if err != nil || st != 200 {
			t.Fatalf("set-up %s: %d %s %v", path, st, ans, err)
		}
	}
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

// THE BINARY, go-sdk's own client at the host instance's own host name: it claims the instance and
// lists its instances (handled rows: signed answers the client verifies). 7.3-5: after a restart — a
// NEW process over the same home — the same client's request on its old session is admitted and
// answered signed, with no new handshake and no 401: the session is the instance's fact. 7.3-6: after
// the home is made again (a new instance at the same origin) the old session names no session there:
// the kernel's plain 401 ERR_SESSION, and go-sdk's client (v1.7.10, "[Auth] Re-handshake once when the
// server drops the session (#449)") shakes hands again once by itself and sends the request again:
// answered 200, signed.
func TestBinaryGoClient(t *testing.T) {
	s := startSigned(t)
	af, sn := goClient(s.p.addr)
	claim := func() (int, string, error) {
		return goFetch(t, af, "POST", s.origin+"/kernel/claim", &authhttp.SimplifiedFetchRequestOptions{
			Headers: map[string]string{"content-type": "application/octet-stream"}, Body: dagcbor.MustEncode(map[string]any{})})
	}
	list := func() (int, string, error) {
		return goFetch(t, af, "POST", s.origin+"/host/instances", &authhttp.SimplifiedFetchRequestOptions{
			Headers: map[string]string{"content-type": "application/json"}, Body: []byte(`{"list":true}`)})
	}
	if st, body, err := claim(); err != nil || st != 200 {
		t.Fatalf("the claim: %d %s %v", st, body, err)
	}
	if st, body, err := list(); err != nil || st != 200 || !strings.Contains(body, `"instances"`) {
		t.Fatalf("the list: %d %s %v", st, body, err)
	}
	if h, u := sn.counts(); h != 1 || u != 0 {
		t.Fatalf("before the restart: %d handshakes, %d 401s (want 1, 0)", h, u)
	}
	s.restart(t)
	if st, body, err := list(); err != nil || st != 200 || !strings.Contains(body, `"instances"`) {
		t.Fatalf("the list on the old session after a restart: %d %s %v", st, body, err)
	}
	if h, u := sn.counts(); h != 1 || u != 0 {
		t.Fatalf("after the restart: %d handshakes, %d 401s (want 1, 0)", h, u)
	}
	s.remake(t)
	if st, body, err := claim(); err != nil || st != 200 {
		t.Fatalf("go-sdk's client at the remade instance: %d %s %v", st, body, err)
	}
	if h, u := sn.counts(); h != 2 || u != 1 {
		t.Fatalf("at the remade instance: %d handshakes, %d 401s (want 2, 1)", h, u)
	}
}

// THE BINARY, the stock TypeScript AuthFetch at http://host.localhost:<port> (Node resolves
// *.localhost): it claims the host instance and lists its instances (signed answers it verifies);
// after a restart (a new process over the same home) the list on its old session is answered with no
// new handshake and no 401 (7.3-5); after the home is made again its claim meets the kernel's plain
// 401, and it shakes hands again by itself and is answered 200 (7.3-6).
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
	if one["claim"] != 200.0 || one["list"] != 200.0 || one["handshakes"] != 1.0 {
		t.Fatalf("phase 1: %v\n%s", one, stderr.String())
	}
	s.restart(t)
	io.WriteString(stdin, "go\n")
	two := next()
	if two["list"] != 200.0 || two["handshakes"] != 1.0 || two["saw401"] != false {
		t.Fatalf("after the restart: %v\n%s", two, stderr.String())
	}
	s.remake(t)
	io.WriteString(stdin, "go\n")
	three := next()
	if three["claim"] != 200.0 || three["handshakes"] != 2.0 || three["saw401"] != true {
		t.Fatalf("at the remade instance: %v\n%s", three, stderr.String())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the TypeScript client: %v\n%s", err, stderr.String())
	}
}
