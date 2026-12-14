package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

// image: images/default's etc/ + etc/apps.json installing the app folders, in order.
func image(t *testing.T, apps ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "image")
	os.MkdirAll(filepath.Join(dir, "etc"), 0o755)
	for _, f := range []string{"config.json", "routes.json"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "images", "default", "etc", f))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, "etc", f), b, 0o644)
	}
	install, _ := json.Marshal(map[string]any{"install": apps})
	os.WriteFile(filepath.Join(dir, "etc", "apps.json"), install, 0o644)
	return dir
}

// tsImage: an image installing the chain app and the chain slice's fixture app txstatus (their etc/
// and bin/ copied).
func tsImage(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	chainApp, app := filepath.Join(d, "chain"), filepath.Join(d, "txstatus")
	for _, c := range [][2]string{{fixture.Chain(), chainApp}, {fixture.Txstatus(), app}} {
		for _, sub := range []string{"etc", "bin"} {
			from := filepath.Join(c[0], sub)
			ents, err := os.ReadDir(from)
			if err != nil {
				t.Fatal(err)
			}
			os.MkdirAll(filepath.Join(c[1], sub), 0o755)
			for _, x := range ents {
				b, err := os.ReadFile(filepath.Join(from, x.Name()))
				if err != nil {
					t.Fatal(err)
				}
				os.WriteFile(filepath.Join(c[1], sub, x.Name()), b, 0o644)
			}
		}
	}
	return image(t, chainApp, app)
}

// host: a `skein run` process; its address read from its log.
type proc struct {
	cmd  *exec.Cmd
	addr string
	log  *bytes.Buffer
	done chan error
}

var listening = regexp.MustCompile(`msg=listening addr=(\S+)`)

func runHost(t *testing.T, bin string, args ...string) *proc {
	t.Helper()
	cmd := exec.Command(bin, append([]string{"run", "-listen", "127.0.0.1:0", "-kernels", "2"}, args...)...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &proc{cmd: cmd, log: &bytes.Buffer{}, done: make(chan error, 1)}
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			p.log.WriteString(sc.Text() + "\n")
			if m := listening.FindStringSubmatch(sc.Text()); m != nil {
				found <- m[1]
			}
		}
		p.done <- cmd.Wait()
	}()
	select {
	case p.addr = <-found:
	case err := <-p.done:
		t.Fatalf("skein run ended: %v\n%s", err, p.log)
	case <-time.After(60 * time.Second):
		cmd.Process.Kill()
		t.Fatalf("skein run did not listen\n%s", p.log)
	}
	return p
}

func (p *proc) wait(t *testing.T) int {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		p.cmd.Process.Kill()
		t.Fatalf("skein run did not stop\n%s", p.log)
	}
	return p.cmd.ProcessState.ExitCode()
}

// The binary as a process: version; a fresh home with no -network refused; run on a fresh home
// (-network regtest; its first start boots the host instance);
// an instance of the chain slice's fixture app txstatus made by a signed create to the host instance
// (go-sdk's BRC-104 client, its first claimant; the image named as the run was given it, -image with a
// relative folder); one HTTP request; stopped and started by signed requests (an unknown handle: the
// check's 404, plain);
// a clean stop (exit 0, no socket in the home); `skein create` is no command; a new run on the home;
// two signals (the next run starts).
func TestBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "version").Output()
	if err != nil || !strings.Contains(string(out), kernelwasm.SHA256()) || !strings.Contains(string(out), "wazero") {
		t.Fatalf("version: %v %s", err, out)
	}
	t.Logf("version:\n%s", out)

	home := filepath.Join(t.TempDir(), "home")
	// A new home naming no network: refused (exit 1), nothing made.
	if out, err := exec.Command(bin, "run", "-home", home, "-listen", "127.0.0.1:0").CombinedOutput(); err == nil || !strings.Contains(string(out), "name its network") {
		t.Fatalf("a new home with no -network: %v\n%s", err, out)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused run made the home: %v", err)
	}
	wd, _ := os.Getwd()
	rel, err := filepath.Rel(wd, tsImage(t))
	if err != nil {
		t.Fatal(err)
	}
	p := runHost(t, bin, "-home", home, "-network", "regtest", "-image", "ts="+rel)
	af := hostCreate(t, p.addr, "ov", "ts")
	// The app's read row (it holds nothing of this txid: its own 404, naming the txid).
	read := "/@ov/txstatus/tx/" + strings.Repeat("00", 32)
	status := func() (int, string) {
		resp, err := http.Get("http://" + p.addr + read)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(body)
	}
	if st, body := status(); st != 404 || !strings.Contains(body, strings.Repeat("00", 32)) {
		t.Fatalf("%d %s", st, body)
	}
	// Stop and start as signed requests to the host instance; an unknown handle is 404.
	until := func(what string, cond func() bool) {
		for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not within 10 s: %s", what)
			}
		}
	}
	if st, body := hostReq(t, af, p.addr, "/host/stop", `{"handle":"ov"}`); st != 200 || !strings.Contains(body, `"stopped"`) {
		t.Fatalf("stop: %d %s", st, body)
	}
	until("ov stopped", func() bool { _, body := status(); return strings.Contains(body, "ERR_NO_INSTANCE") })
	// The check's refusal is plain: go-sdk's client takes no unsigned answer, and names it.
	_, port, _ := net.SplitHostPort(p.addr)
	if _, _, err := goFetch(t, af, "POST", "http://host.localhost:"+port+"/host/stop", &authhttp.SimplifiedFetchRequestOptions{
		Headers: map[string]string{"content-type": "application/json"}, Body: []byte(`{"handle":"nobody"}`)}); err == nil ||
		!strings.Contains(err.Error(), "(status 404)") || !strings.Contains(err.Error(), "ERR_NO_INSTANCE") {
		t.Fatalf("stop of an unknown handle: %v", err)
	}
	if st, body := hostReq(t, af, p.addr, "/host/start", `{"handle":"ov"}`); st != 200 || !strings.Contains(body, `"running"`) {
		t.Fatalf("start: %d %s", st, body)
	}
	until("ov started", func() bool {
		st, body := status()
		return st == 404 && strings.Contains(body, strings.Repeat("00", 32))
	})
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}
	if ents, err := os.ReadDir(home); err == nil {
		for _, e := range ents {
			if e.Type()&os.ModeSocket != 0 {
				t.Fatalf("a socket in the home: %s", e.Name())
			}
		}
	}
	// the CLI's create, stop and start are gone (the host instance does those jobs)
	for _, cmd := range []string{"create", "stop", "start"} {
		c := exec.Command(bin, cmd, "-home", home, "ov2", rel)
		if out, err := c.CombinedOutput(); c.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "unknown command") {
			t.Fatalf("skein %s: %v %s", cmd, err, out)
		}
	}
	// a new run on the home (the LOCK released). A request still sending its body holds the stop
	// in its grace; a second signal then exits at once (1), the store not closed.
	p = runHost(t, bin, "-home", home)
	conn, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /@ov/txstatus/submit HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nabc")
	time.Sleep(300 * time.Millisecond)
	p.cmd.Process.Signal(syscall.SIGTERM)
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 1 || time.Since(start) > 3*time.Second {
		t.Fatalf("two signals: exit %d after %v\n%s", code, time.Since(start), p.log)
	}
	if !strings.Contains(p.log.String(), "second signal") {
		t.Fatalf("%s", p.log)
	}
	p = runHost(t, bin, "-home", home)
	if st, body := status(); st != 404 || !strings.Contains(body, strings.Repeat("00", 32)) {
		t.Fatalf("%d %s", st, body)
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}
}

// The OpNS app (skein-opns, SKEIN_OPNS_DIR: unset → skipped, set but unusable → failed) through the
// built binary: `skein run -image opns=<the app's own image folder>` (its image/: the default image's
// rows, apps.json installing ../zig-out/dist/opns, which `zig build dist` writes), created by a signed
// request to the host instance and its topic and lookup registered over HTTP by the same go-sdk
// BRC-104 client (its root) at the host name opns.localhost (skein-opns 0.2.0 configures nothing: a topic is served only once root
// registers it), then its reads over HTTP by /@opns/… and by the host name opns.localhost. The binary
// feeds its chain no headers (regtest), so the mined genesis is refused by the chain (400 ERR_BEEF)
// and the mining frontier stays empty. Skipped until step 5 ports the app (apptest.NotPorted).
func TestBinaryOpNS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	apptest.OpNS(t) // the variable named and the app's files there, or skip / fail
	appRoot := os.Getenv(apptest.OpnsEnv)
	img := filepath.Join(appRoot, "image")
	if _, err := os.Stat(filepath.Join(appRoot, "zig-out", "dist", "opns", "etc", "app.json")); err != nil {
		t.Fatalf("%s=%s: no zig-out/dist/opns (run zig build dist there): %v", apptest.OpnsEnv, appRoot, err)
	}
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	home := filepath.Join(t.TempDir(), "home")
	p := runHost(t, bin, "-home", home, "-network", "regtest", "-image", "opns="+img)
	af := hostCreate(t, p.addr, "opns", "opns")
	_, port, _ := net.SplitHostPort(p.addr)
	setUpHTTP(t, af, "http://opns.localhost:"+port, apptest.OpnsRegistrations)
	get := func(host, path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", "http://"+p.addr+path, nil)
		if host != "" {
			req.Host = host
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get("", "/@opns/opns/listTopicManagers"); code != 200 || !strings.Contains(body, `"tm_opns"`) {
		t.Fatalf("listTopicManagers: %d %s", code, body)
	}
	if code, body := get("", "/@opns/opns/listLookupServiceProviders"); code != 200 || !strings.Contains(body, `"ls_opns"`) {
		t.Fatalf("listLookupServiceProviders: %d %s", code, body)
	}
	for _, host := range []string{"", "opns.localhost"} {
		prefix := "/@opns"
		if host != "" {
			prefix = ""
		}
		if code, body := get(host, prefix+"/opns/mine/b"); code != 404 || body != `{"error":"No outpoint found"}` {
			t.Fatalf("%q mine/b: %d %s", host, code, body)
		}
		if code, body := get(host, prefix+"/opns/origin/s"); code != 404 || body != `{"error":"Name not registered"}` {
			t.Fatalf("%q origin/s: %d %s", host, code, body)
		}
	}
	// The genesis, as a mined transaction in a regtest block the host was never told of: the overlay's
	// check passes it (tm_opns admits it), the chain refuses it (no header), nothing is recorded.
	raw, err := os.ReadFile(filepath.Join(appRoot, "src", "fixtures", "opns", "58b7558ea379f24266c7e2f5fe321992ad9a724fd7a87423ba412677179ccb25.hex"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := transaction.NewTransactionFromHex(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	chaintest.New(t).Mine(g)
	resp, err := http.Post("http://"+p.addr+"/@opns/opns/submit", "application/octet-stream", bytes.NewReader(chaintest.BEEF(t, g)))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 || !strings.Contains(string(b), `"ERR_BEEF"`) {
		t.Fatalf("the genesis: %d %s", resp.StatusCode, b)
	}
	t.Logf("the genesis, no header at the chain: %d %s", resp.StatusCode, b)
	if code, body := get("", "/@opns/opns/mine/b"); code != 404 || body != `{"error":"No outpoint found"}` {
		t.Fatalf("mine/b after the refused genesis: %d %s", code, body)
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}
}

// An unknown command → 2.
func TestUnknownCommand(t *testing.T) {
	var b bytes.Buffer
	if cli([]string{"nope"}, io.Discard, &b) != 2 || !strings.Contains(b.String(), "unknown command") {
		t.Fatal(b.String())
	}
}

// hostCreate: handle made on the running binary at addr through its host instance (design section 8):
// go-sdk's BRC-104 client claims the host instance (a fresh home's: its first claimant is root) and
// asks POST /host/create {handle, image} (image: a name the run was given with -image); then waited for
// until the instance's card answers. The client (root of both) is returned.
func hostCreate(t *testing.T, addr, handle, image string) *authhttp.AuthFetch {
	t.Helper()
	af, _ := goClient(addr)
	_, port, _ := net.SplitHostPort(addr)
	st, body, err := goFetch(t, af, "POST", "http://host.localhost:"+port+"/kernel/claim", &authhttp.SimplifiedFetchRequestOptions{
		Headers: map[string]string{"content-type": "application/octet-stream"}, Body: dagcbor.MustEncode(map[string]any{})})
	if err != nil || st != 200 {
		t.Fatalf("the claim of the host instance: %d %s %v", st, body, err)
	}
	if st, body := hostReq(t, af, addr, "/host/create", fmt.Sprintf(`{"handle":%q,"image":%q}`, handle, image)); st != 200 {
		t.Fatalf("create %s: %d %s", handle, st, body)
	}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		resp, err := http.Get("http://" + addr + "/@" + handle + "/.well-known/skein")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return af
			}
		}
		if time.Now().After(end) {
			t.Fatalf("%s not made within 30 s", handle)
		}
	}
}

// hostReq: a signed POST of body (JSON) to the host instance's path at the binary at addr.
func hostReq(t *testing.T, af *authhttp.AuthFetch, addr, path, body string) (int, string) {
	t.Helper()
	_, port, _ := net.SplitHostPort(addr)
	st, ans, err := goFetch(t, af, "POST", "http://host.localhost:"+port+path, &authhttp.SimplifiedFetchRequestOptions{
		Headers: map[string]string{"content-type": "application/json"}, Body: []byte(body)})
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return st, ans
}
