package control

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/door"
)

// control.ts against Go (fixtures/control-vectors.ts → testdata/control/lines.json), and each side's client
// against the other's server.

func stub(handle string, request []byte) (string, int, []byte, error) {
	if handle == "fail" {
		return "", 0, nil, errors.New("no instance fail")
	}
	if handle == "late" {
		time.Sleep(300 * time.Millisecond)
	}
	rev := make([]byte, len(request))
	for i, b := range request {
		rev[len(request)-1-i] = b
	}
	return "bafy-" + handle, 200 + len(request), rev, nil
}

type vectors struct {
	Mode  string
	Lines []struct {
		Name, Request, Answer string
		Chunks                int
	}
	TooLong string
	Asks    []struct {
		Handle, Request string
		Ms              *int
		Answer          map[string]any
	}
	Second   string
	Replaced string
}

func load(t *testing.T) vectors {
	b, err := os.ReadFile("../testdata/control/lines.json")
	if err != nil {
		t.Fatalf("%v (node --experimental-strip-types --no-warnings host-go/fixtures/control-vectors.ts)", err)
	}
	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func send(t *testing.T, path string, b []byte, chunks int) []byte {
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	step := (len(b) + chunks - 1) / chunks
	go func() {
		for i := 0; i < len(b); i += step {
			end := i + step
			if end > len(b) {
				end = len(b)
			}
			c.Write(b[i:end])
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(400 * time.Millisecond)
		c.(*net.UnixConn).CloseWrite()
	}()
	var got bytes.Buffer
	buf := make([]byte, 4096)
	for {
		n, err := c.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			return got.Bytes()
		}
	}
}

func TestLines(t *testing.T) {
	v := load(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "host.sock")
	l, err := Listen(path, stub, nil)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if m := st.Mode().Perm(); m != 0o600 || v.Mode != "600" {
		t.Errorf("mode %o, Node %s", m, v.Mode)
	}
	for _, c := range v.Lines {
		req, _ := hex.DecodeString(c.Request)
		got := send(t, path, req, c.Chunks)
		if hex.EncodeToString(got) != c.Answer {
			want, _ := hex.DecodeString(c.Answer)
			t.Errorf("%s:\n Go   %q\n Node %q", c.Name, got, want)
		}
	}
	big := bytes.Repeat([]byte{'a'}, MaxLine+10)
	if got := send(t, path, big, 64); hex.EncodeToString(got) != v.TooLong {
		t.Errorf("too long: %q", got)
	}
	// a second listener on a socket that answers
	if _, err := Listen(path, stub, nil); err == nil || strings.Replace(err.Error(), path, "<path>", 1) != v.Second {
		t.Errorf("second listener: %v, Node %s", err, v.Second)
	}
	// Request against the Go server: the Node client's results
	for _, a := range v.Asks {
		req, _ := hex.DecodeString(a.Request)
		timeout := 60 * time.Second
		if a.Ms != nil {
			timeout = time.Duration(*a.Ms) * time.Millisecond
		}
		entry, status, body, err := Request(path, a.Handle, req, timeout)
		checkAsk(t, "Go client, Go server", a.Handle, entry, status, body, err, a.Answer, path)
	}
	l.Close()
	if _, err := os.Stat(path); err == nil {
		t.Error("the socket file is left after Close")
	}
	if _, _, _, err := Request(path, "a", nil, time.Second); err != ErrNoRouter {
		t.Errorf("after close: %v", err)
	}
	// a socket file left by a host that is gone: replaced
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatal("no stale socket made")
	}
	if l2, err := Listen(path, stub, nil); err != nil {
		t.Errorf("a stale socket: %v (Node: %s)", err, v.Replaced)
	} else {
		l2.Close()
	}
	t.Logf("%d lines + too long byte-equal; the refusal of a second listener; %d requests; close and a stale socket", len(v.Lines), len(v.Asks))
}

func checkAsk(t *testing.T, what, handle, entry string, status int, body []byte, err error, want map[string]any, path string) {
	t.Helper()
	switch {
	case want["thrown"] != nil:
		if err == nil || strings.Replace(err.Error(), path, "<path>", 1) != want["thrown"] {
			t.Errorf("%s %s: %v, Node threw %v", what, handle, err, want["thrown"])
		}
	case want["ok"] == false:
		if err == nil || err.Error() != want["error"] {
			t.Errorf("%s %s: %v, Node %v", what, handle, err, want["error"])
		}
	default:
		gotBody := ""
		if len(body) > 0 {
			gotBody = base64.StdEncoding.EncodeToString(body)
		}
		if err != nil || entry != want["entry"] || float64(status) != want["status"] || gotBody != want["body"] {
			t.Errorf("%s %s: %s %d %q %v, Node %v", what, handle, entry, status, body, err, want)
		}
	}
}

func repo(t *testing.T) string {
	wd, _ := os.Getwd()
	return filepath.Join(wd, "../..")
}

func node(t *testing.T, args ...string) *exec.Cmd {
	cmd := exec.Command("node", append([]string{"--experimental-strip-types", "--no-warnings", filepath.Join(repo(t), "host-go/fixtures/control-vectors.ts")}, args...)...)
	cmd.Dir = repo(t)
	return cmd
}

// TestAcross: the Go client against Node's server, the Node client against Go's server.
func TestAcross(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	v := load(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "host.sock")
	srv := node(t, "serve", path)
	stdin, _ := srv.StdinPipe()
	out, _ := srv.StdoutPipe()
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	if line, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(line) != "ready" {
		t.Fatalf("node serve: %q", line)
	}
	for _, a := range v.Asks {
		req, _ := hex.DecodeString(a.Request)
		timeout := 60 * time.Second
		if a.Ms != nil {
			timeout = time.Duration(*a.Ms) * time.Millisecond
		}
		entry, status, body, err := Request(path, a.Handle, req, timeout)
		checkAsk(t, "Go client, Node server", a.Handle, entry, status, body, err, a.Answer, path)
	}
	if _, err := Listen(path, stub, nil); err == nil || strings.Replace(err.Error(), path, "<path>", 1) != v.Second {
		t.Errorf("Go beside Node: %v", err)
	}
	stdin.Close()
	srv.Wait()

	path2 := filepath.Join(dir, "go.sock")
	l, err := Listen(path2, stub, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, a := range v.Asks {
		args := []string{"ask", path2, a.Handle, a.Request}
		if a.Ms != nil {
			args = append(args, strconv.Itoa(*a.Ms))
		}
		b, err := node(t, args...).Output()
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		json.Unmarshal(b, &got)
		if th, ok := got["thrown"].(string); ok {
			got["thrown"] = strings.Replace(th, path2, "<path>", 1)
		}
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(a.Answer)
		if !bytes.Equal(gj, wj) {
			t.Errorf("Node client, Go server %s: %s, want %s", a.Handle, gj, wj)
		}
	}
}

// R-control (plan-go-host-g3-g5.md I.17): with Ops that has no op of its own, every Node vector line is answered
// byte for byte as with none; an owner's op is answered beside `message` (fields spread, a list under "result",
// an error's text), and any line that is no object naming a string op still gets Node's text.
func TestOps(t *testing.T) {
	v := load(t)
	path := filepath.Join(t.TempDir(), "host.sock")
	none := func(op string, line map[string]any) (any, error) { return nil, ErrUnknownOp }
	l, err := Listen(path, stub, none)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range v.Lines {
		req, _ := hex.DecodeString(c.Request)
		if got := send(t, path, req, c.Chunks); hex.EncodeToString(got) != c.Answer {
			want, _ := hex.DecodeString(c.Answer)
			t.Errorf("%s with Ops:\n Go   %q\n Node %q", c.Name, got, want)
		}
	}
	l.Close()

	l, err = Listen(path, stub, func(op string, line map[string]any) (any, error) {
		switch op {
		case "fields":
			return door.Obj{{K: "a", V: 1}, {K: "b", V: line["x"]}}, nil
		case "list":
			return []string{"x", "y"}, nil
		case "none":
			return nil, nil
		case "fails":
			return nil, errors.New("it failed")
		}
		return nil, ErrUnknownOp
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for line, want := range map[string]string{
		`{"op":"fields","x":"y"}`: `{"ok":true,"a":1,"b":"y"}`,
		`{"op":"list"}`:           `{"ok":true,"result":["x","y"]}`,
		`{"op":"none"}`:           `{"ok":true}`,
		`{"op":"fails"}`:          `{"ok":false,"error":"it failed"}`,
		`{"op":"other"}`:          `{"ok":false,"error":"want {op: \"message\", handle, request}"}`,
		`{"op":1}`:                `{"ok":false,"error":"want {op: \"message\", handle, request}"}`,
		`["list"]`:                `{"ok":false,"error":"want {op: \"message\", handle, request}"}`,
		`{"op":"message"}`:        `{"ok":false,"error":"a message names its instance (handle)"}`,
		`not json`:                `{"ok":false,"error":"not JSON"}`,
	} {
		if got := string(send(t, path, []byte(line+"\n"), 1)); got != want+"\n" {
			t.Errorf("%s: %q, want %q", line, got, want)
		}
	}
}
