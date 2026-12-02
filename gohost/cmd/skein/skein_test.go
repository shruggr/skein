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

	"github.com/shruggr/skein/gohost/internal/apptest"
	"github.com/shruggr/skein/gohost/kernelwasm"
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

// The binary as a process: version; run on a fresh home (the node made from -node-image); create an
// overlay through the admin socket with `skein create` (a relative image path); one HTTP request; a
// clean stop (exit 0, the socket gone); a new run on the home; two signals (the next run starts);
// create with no host running.
func TestBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	chainDir, overlayDir := apptest.Chain(t), apptest.Overlay(t)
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
	p := runHost(t, bin, "-home", home, "-node-image", image(t, chainDir))
	ovImg := image(t, overlayDir)
	wd, _ := os.Getwd()
	rel, err := filepath.Rel(wd, ovImg)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(bin, "create", "-home", home, "ov", rel)
	if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), `"handle":"ov"`) {
		t.Fatalf("create: %v %s", err, out)
	}
	resp, err := http.Get("http://" + p.addr + "/@ov/overlay/listTopicManagers")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "tm_demo") {
		t.Fatalf("%d %s", resp.StatusCode, body)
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
	fmt.Fprintf(conn, "POST /@ov/overlay/submit HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nabc")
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
	resp, err = http.Get("http://" + p.addr + "/@ov/overlay/listTopicManagers")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}
}

// The binary as a process with NO chain node (WP-H10): run on a fresh home without -node-image
// listens and says it has no chain node; `skein create` makes an overlay; its read row answers; a
// clean stop; a second run on the home serves the same and stops cleanly.
func TestBinaryNoNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals")
	}
	overlayDir := apptest.Overlay(t)
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	home := filepath.Join(t.TempDir(), "home")
	p := runHost(t, bin, "-home", home)
	ovImg := image(t, overlayDir)
	if out, err := exec.Command(bin, "create", "-home", home, "ov", ovImg).CombinedOutput(); err != nil || !strings.Contains(string(out), `"handle":"ov"`) {
		t.Fatalf("create: %v %s", err, out)
	}
	read := func(p *proc) {
		t.Helper()
		resp, err := http.Get("http://" + p.addr + "/@ov/overlay/listTopicManagers")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(body), "tm_demo") {
			t.Fatalf("%d %s", resp.StatusCode, body)
		}
	}
	read(p)
	p.cmd.Process.Signal(syscall.SIGTERM)
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit %d\n%s", code, p.log)
	}
	if !strings.Contains(p.log.String(), "no chain node") {
		t.Fatalf("%s", p.log)
	}
	if _, err := os.Stat(filepath.Join(home, "host.sock")); err == nil {
		t.Fatal("the socket is left")
	}
	p = runHost(t, bin, "-home", home)
	read(p)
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
