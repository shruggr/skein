package admin

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/engine/wazero"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store/mem"
)

var root = filepath.Join("..", "..")

func copyDir(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// setup: a Maker over an in-memory store; an image of the fixture app txstatus and an overlay image
// in a temp dir.
func setup(t *testing.T) (m *boot.Maker, ts, ov string) {
	t.Helper()
	e, err := kernel.NewEngine(wazero.New(wazero.Options{}), kernelwasm.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	s := mem.New()
	p, err := pool.New(pool.Config{Engine: e, Store: s})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	k, _ := ec.NewPrivateKey()
	m = boot.New(boot.Config{Pool: p, Store: s, Keys: func() *keys.Keys { ks, _ := keys.Master(k, "", 0); return ks }(), Domain: "localhost", Network: "regtest"})
	d := t.TempDir()
	for name, app := range map[string]string{"ts": "txstatus", "ov": "overlay"} {
		copyDir(t, filepath.Join(root, "images", "default", "etc"), filepath.Join(d, name, "etc"))
		os.WriteFile(filepath.Join(d, name, "etc", "apps.json"), []byte(`{"install": ["../`+app+`"]}`), 0o644)
	}
	copyDir(t, filepath.Join(root, "kernel-zig", "test", "call", "txstatus", "etc"), filepath.Join(d, "txstatus", "etc"))
	copyDir(t, filepath.Join(root, "kernel-zig", "test", "call", "txstatus", "bin"), filepath.Join(d, "txstatus", "bin"))
	copyDir(t, filepath.Join(root, "kernel-zig", "test", "boot", "overlay"), filepath.Join(d, "overlay"))
	return m, filepath.Join(d, "ts"), filepath.Join(d, "ov")
}

// serve: the admin surface on a socket in a temp dir; a client that dials it.
func serve(t *testing.T, m *boot.Maker) (string, *http.Client) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "host.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: Handler(m, nil)}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock, &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
}

func do(t *testing.T, c *http.Client, method, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://admin/instances", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	var v map[string]any
	if len(b) > 0 && r.Header.Get("Content-Type") == "application/json" {
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatalf("%s: %q", err, b)
		}
	}
	return r.StatusCode, v
}

func body(h, img string) string {
	b, _ := json.Marshal(map[string]string{"handle": h, "image": img})
	return string(b)
}

// Create two instances over the socket, then list them.
func TestCreateAndList(t *testing.T) {
	m, ts, ov := setup(t)
	sock, c := serve(t, m)
	st, err := os.Lstat(sock)
	if err != nil || st.Mode()&os.ModeSocket == 0 || st.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", st.Mode(), err)
	}
	code, v := do(t, c, "POST", body("ts", ts))
	if code != 201 || v["handle"] != "ts" || v["apps"].([]any)[0] != "txstatus" || !strings.HasPrefix(v["genesis"].(string), "bafy") {
		t.Fatal(code, v)
	}
	code, v = do(t, c, "POST", body("ov1", ov))
	if code != 201 || v["apps"].([]any)[0] != "overlay" {
		t.Fatal(code, v)
	}
	code, v = do(t, c, "GET", "")
	l := v["instances"].([]any)
	if code != 200 || len(l) != 2 || l[0].(map[string]any)["handle"] != "ov1" || l[1].(map[string]any)["handle"] != "ts" {
		t.Fatal(code, v)
	}
}

// Every error, its status and body.
func TestErrors(t *testing.T) {
	m, ts, ov := setup(t)
	_, c := serve(t, m)
	os.Symlink(filepath.Join(ts, "etc", "routes.json"), filepath.Join(ov, "etc", "link.json"))
	noRoutes := filepath.Join(t.TempDir(), "img")
	os.MkdirAll(filepath.Join(noRoutes, "etc"), 0o755)
	os.WriteFile(filepath.Join(noRoutes, "etc", "apps.json"), []byte(`{"install": []}`), 0o644)

	if code, _ := do(t, c, "POST", body("ts", ts)); code != 201 {
		t.Fatal(code)
	}
	for _, x := range []struct {
		body, field string
		code        int
	}{
		{`not json`, "error", 400},
		{`{"handle": "a", "image": "/x", "extra": 1}`, "error", 400},
		{`{"handle": "a"}`, "error", 400},
		{`{"handle": "a", "image": "/x"} {}`, "error", 400},
		{body("a", "relative/img"), "error", 422},
		{body("ts", ts), "error", 409},
		{body("a b", ts), "refused", 422},
		{body("a", noRoutes), "refused", 422},
		{body("a", ov), "error", 422},
		{body("", ts), "error", 422},
	} {
		code, v := do(t, c, "POST", x.body)
		if code != x.code || v[x.field] == nil {
			t.Errorf("%s: %d %v", x.body, code, v)
		}
	}
	// the kernel's refusal, its text exactly as given
	if _, v := do(t, c, "POST", body("a b", ts)); v["refused"] != `handle "a b": one or more of ASCII letters, digits, -, _ and .` {
		t.Errorf("%v", v)
	}
	if code, _ := do(t, c, "PUT", ""); code != 405 {
		t.Errorf("PUT: %d", code)
	}
	r, err := c.Get("http://admin/other")
	if err != nil || r.StatusCode != 404 {
		t.Errorf("other: %v %v", r, err)
	}
}

// A stale socket is removed; a regular file or a live socket at the path refuses the start;
// closing the listener removes the file.
func TestListen(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "host.sock")
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Fatal("no stale socket made")
	}
	l, err := Listen(path)
	if err != nil {
		t.Fatalf("a stale socket: %v", err)
	}
	if _, err := Listen(path); err == nil || !strings.Contains(err.Error(), "another host is listening") {
		t.Errorf("a live socket: %v", err)
	}
	l.Close()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("closing left the file: %v", err)
	}
	os.WriteFile(path, []byte("x"), 0o600)
	if _, err := Listen(path); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("a regular file: %v", err)
	}
}
