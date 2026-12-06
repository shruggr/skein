package main

import (
	"bufio"
	"bytes"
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

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

// image: images/default's etc/ + etc/apps.json installing the app folder.
func image(t *testing.T, app string) string {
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
	os.WriteFile(filepath.Join(dir, "etc", "apps.json"), []byte(fmt.Sprintf(`{"install": [%q]}`, app)), 0o644)
	return dir
}

// tsImage: an image installing the chain slice's fixture app txstatus (its etc/ and bin/ copied).
func tsImage(t *testing.T) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), "txstatus")
	for _, sub := range []string{"etc", "bin"} {
		from := filepath.Join(fixture.Txstatus(), sub)
		ents, err := os.ReadDir(from)
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Join(app, sub), 0o755)
		for _, x := range ents {
			b, err := os.ReadFile(filepath.Join(from, x.Name()))
			if err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(app, sub, x.Name()), b, 0o644)
		}
	}
	return image(t, app)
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

// The binary as a process: version; run on a fresh home; create an instance of
// the chain slice's fixture app txstatus through the admin socket with `skein create` (a relative
// image path); one HTTP request; a clean stop (exit 0, the socket gone); a new run on the home; two
// signals (the next run starts); create with no host running.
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
	p := runHost(t, bin, "-home", home)
	wd, _ := os.Getwd()
	rel, err := filepath.Rel(wd, tsImage(t))
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(bin, "create", "-home", home, "ov", rel)
	if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), `"handle":"ov"`) {
		t.Fatalf("create: %v %s", err, out)
	}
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
	// H5: `skein stop` and `skein start` over the admin socket; an unknown handle is an error.
	if out, err := exec.Command(bin, "stop", "-home", home, "ov").CombinedOutput(); err != nil || !strings.Contains(string(out), `"stopped":true`) {
		t.Fatalf("stop: %v %s", err, out)
	}
	if st, body := status(); st != 404 || !strings.Contains(body, "ERR_NO_INSTANCE") {
		t.Fatalf("a stopped instance answered %d %s", st, body)
	}
	if out, err := exec.Command(bin, "stop", "-home", home, "nobody").CombinedOutput(); err == nil || !strings.Contains(string(out), "no such instance") {
		t.Fatalf("stop of an unknown handle: %v %s", err, out)
	}
	if out, err := exec.Command(bin, "start", "-home", home, "ov").CombinedOutput(); err != nil || !strings.Contains(string(out), `"stopped":false`) {
		t.Fatalf("start: %v %s", err, out)
	}
	if st, body := status(); st != 404 || !strings.Contains(body, strings.Repeat("00", 32)) {
		t.Fatalf("a started instance answered %d %s", st, body)
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}
	if _, err := os.Stat(filepath.Join(home, "host.sock")); err == nil {
		t.Fatal("the socket is left")
	}
	// create with no host running
	c = exec.Command(bin, "create", "-home", home, "ov2", rel)
	if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "no host is running") {
		t.Fatalf("create with no host: %v %s", err, out)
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
// built binary: `skein run`, `skein create opns <the app's own image folder>`
// (its image/: the default image's rows, apps.json installing ../zig-out/dist/opns, which `zig build
// dist` writes), claimed and its topic and lookup registered over HTTP by go-sdk's BRC-104 client at
// the host name opns.localhost (skein-opns 0.2.0 configures nothing: a topic is served only once root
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
	p := runHost(t, bin, "-home", home)
	c := exec.Command(bin, "create", "-home", home, "opns", img)
	if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), `"handle":"opns"`) || !strings.Contains(string(out), `"own_chain":false`) {
		t.Fatalf("create: %v %s", err, out)
	}
	_, port, _ := net.SplitHostPort(p.addr)
	setUpHTTP(t, p.addr, "http://opns.localhost:"+port, apptest.OpnsRegistrations)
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
