// Package goclient is milestone G1's step 10 (plan-go-host-g1-g2.md G1): go-sdk's own BRC-104 client
// (auth/clients/authhttp) against each fixture host — the Node host (itest/nodehost.ts) and the Go host
// (itest/gohost, SQLite), each fresh, the same keys, clock and seeded randomness on the host side and
// cryptotest.SetGlobalRandom on the client's — the handshake and two signed requests; every exchange on the
// wire (status, headers but the transport's, body) equal between the two hosts, and the client verifies each
// signed reply. go-sdk's AuthFetch does not shake hands again after a host's plain 401 (GH6 finding F3, plan Q1:
// front/goclient_test.go reproduces it); that case is not here.
//
// Needs node and the repository's node_modules (skipped with a message otherwise); builds itest/gohost itself.
package goclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/cryptotest"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

var repo = func() string { _, f, _, _ := runtime.Caller(0); return filepath.Clean(filepath.Join(filepath.Dir(f), "../../..")) }()

type exchange struct {
	Method, URL string
	Status      int
	Headers     map[string]string
	Body        string
}

// recorder: the client's transport — every connection dialled to 127.0.0.1 (the instance's hostname form,
// a.localhost:<port>, keeps its Host), every exchange recorded.
type recorder struct {
	rt  http.RoundTripper
	log []exchange
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := r.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(b))
	h := map[string]string{}
	for k, v := range res.Header {
		switch k = strings.ToLower(k); k {
		case "date", "connection", "keep-alive", "content-length", "transfer-encoding":
		default:
			h[k] = strings.Join(v, ", ")
		}
	}
	r.log = append(r.log, exchange{Method: req.Method, URL: req.URL.String(), Status: res.StatusCode, Headers: h, Body: hex.EncodeToString(b)})
	return res, nil
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func copyDir(t *testing.T, from, to string) {
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
}

// images: the G1 image (drive-g1.ts prepare): images/default's rows, the test app and the chain stage's stand-in.
func images(t *testing.T) string {
	work := t.TempDir()
	copyDir(t, filepath.Join(repo, "programs/test/next-app"), filepath.Join(work, "apps/next-app"))
	copyDir(t, filepath.Join(repo, "host-go/fixtures/apps/stage-chain"), filepath.Join(work, "apps/stage-chain"))
	wasm, err := os.ReadFile(filepath.Join(repo, "kernel-zig/test/call/chain.wasm"))
	if err != nil {
		t.Skipf("no kernel-zig/test/call/chain.wasm (cd kernel-zig && zig build --release): %v", err)
	}
	os.MkdirAll(filepath.Join(work, "apps/stage-chain/bin"), 0o755)
	os.WriteFile(filepath.Join(work, "apps/stage-chain/bin/chain.wasm"), wasm, 0o755)
	img := filepath.Join(work, "images/g1/etc")
	os.MkdirAll(img, 0o755)
	var rows []any
	b, err := os.ReadFile(filepath.Join(repo, "images/default/etc/routes.json"))
	if err != nil {
		t.Fatal(err)
	}
	json.Unmarshal(b, &rows)
	rb, _ := json.Marshal(rows)
	os.WriteFile(filepath.Join(img, "routes.json"), rb, 0o644)
	os.WriteFile(filepath.Join(img, "config.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(img, "apps.json"), []byte(`{"install":["../../apps/next-app","../../apps/stage-chain"],"routes":[`+
		`{"kind":"request","path":"/ping","role":"user","handler":"next.main.handle"},`+
		`{"kind":"request","path":"/spend","role":"anyone","checks":["next.main.pass"],"recheck":"next.main.unspent","handler":"next.main.handle"},`+
		`{"kind":"request","path":"/door1","role":"anyone","checks":["chain.beef"],"handler":"next.main.handle"}]}`), 0o644)
	return filepath.Join(work, "images")
}

func buildGohost(t *testing.T) string {
	goBin, err := exec.LookPath("go")
	if err != nil {
		goBin = filepath.Join(runtime.GOROOT(), "bin", "go")
	}
	out := filepath.Join(t.TempDir(), "gohost")
	c := exec.Command(goBin, "build", "-o", out, "./itest/gohost")
	c.Dir = filepath.Join(repo, "host-go")
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("go build ./itest/gohost: %v\n%s", err, b)
	}
	return out
}

// start: a fixture host on a fresh home; it is stopped when the test ends.
func start(t *testing.T, kind, gohost, imagesDir string, port int) {
	home, err := os.MkdirTemp("", "g1-goclient-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	ctl := freePort(t)
	config := filepath.Join(repo, "host-go/itest/config.json")
	var c *exec.Cmd
	if kind == "node" {
		c = exec.Command("node", "--experimental-strip-types", "--no-warnings", "--import", "./host-go/fixtures/pin-random.ts",
			"host-go/itest/nodehost.ts", config, home, strconv.Itoa(port), strconv.Itoa(ctl), imagesDir)
	} else {
		c = exec.Command(gohost, "serve", config, home, strconv.Itoa(port), strconv.Itoa(ctl), imagesDir, "sqlite")
	}
	c.Dir = repo
	c.Env = append(os.Environ(), "SKEIN_TEST_SEED=g1 goclient host")
	c.Stderr = os.Stderr
	stdout, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.Contains(sc.Text(), "ready") {
				ready <- true
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatalf("%s host ended before ready", kind)
		}
	case <-time.After(60 * time.Second):
		c.Process.Kill()
		t.Fatalf("%s host: not ready in 60 s", kind)
	}
	t.Cleanup(func() {
		http.Post(fmt.Sprintf("http://127.0.0.1:%d/stop", ctl), "text/plain", nil)
		done := make(chan struct{})
		go func() { c.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			c.Process.Kill()
		}
	})
}

func key(t *testing.T, hexText string) *ec.PrivateKey {
	k, err := ec.PrivateKeyFromHex(hexText)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestGoSDKClientAgainstBothHosts(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node: the Node fixture host cannot run")
	}
	if _, err := os.Stat(filepath.Join(repo, "node_modules/@bsv/sdk")); err != nil {
		t.Skip("no node_modules (npm ci): the Node fixture host cannot run")
	}
	var cfg struct{ Keys map[string]string }
	b, err := os.ReadFile(filepath.Join(repo, "host-go/itest/config.json"))
	if err != nil {
		t.Fatal(err)
	}
	json.Unmarshal(b, &cfg)
	imagesDir := images(t)
	gohost := buildGohost(t)
	port := freePort(t)
	runs := map[string][]exchange{}
	for _, kind := range []string{"node", "go"} {
		t.Run(kind, func(t *testing.T) {
			start(t, kind, gohost, imagesDir, port)
			cryptotest.SetGlobalRandom(t, 1)
			rec := &recorder{rt: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			}}}
			client := authhttp.New(sdkwallet.NewTestWallet(t, key(t, cfg.Keys["client"])), authhttp.WithHttpClientTransport(rec), authhttp.WithoutLogging())
			base := fmt.Sprintf("http://a.localhost:%d", port)
			for i, body := range []string{`{"go":1}`, `{"go":2}`} {
				r, err := client.Fetch(context.Background(), base+"/next/user", &authhttp.SimplifiedFetchRequestOptions{
					Method: "POST", Headers: map[string]string{"content-type": "application/json"}, Body: []byte(body)})
				if err != nil {
					t.Fatalf("request %d: %v", i, err)
				}
				rb, _ := io.ReadAll(r.Body)
				if r.StatusCode != 200 {
					t.Fatalf("request %d: %d %s", i, r.StatusCode, rb)
				}
				t.Logf("request %d: %d, %d bytes of dag-cbor (the reply verified by go-sdk)", i, r.StatusCode, len(rb))
			}
			runs[kind] = rec.log
		})
	}
	n, g := runs["node"], runs["go"]
	if len(n) == 0 || len(g) == 0 {
		t.Fatal("a host's run did not finish")
	}
	if len(n) != len(g) {
		t.Fatalf("exchanges: node %d, go %d", len(n), len(g))
	}
	for i := range n {
		a, _ := json.Marshal(n[i])
		b, _ := json.Marshal(g[i])
		if !bytes.Equal(a, b) {
			t.Errorf("exchange %d differs:\n node %s\n go   %s", i, a, b)
		}
	}
	t.Logf("%d exchanges on the wire (the handshake and two signed requests), byte-equal between the Node host and the Go host", len(n))
}
