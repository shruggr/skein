// Package fakes starts host-go/fixtures/fakes.ts (the Node host's FakeArcade and the fake chaintracks,
// as one process on loopback) and speaks its control port. Tests only: nothing here dials anything but
// 127.0.0.1.
package fakes

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Fakes is one running fakes.ts.
type Fakes struct {
	Control    string
	ArcadeURL  string
	EventsURL  string
	StreamURL  string // the fake chaintracks' tip stream
	HeadersURL string // its history endpoint
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	client     *http.Client
}

// Repo is the skein repository's root (this file is host-go/internal/fakes/fakes.go).
func Repo() string {
	_, f, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(f), "../../.."))
}

// Start runs fakes.ts; it is stopped when the test ends.
func Start(t testing.TB) *Fakes {
	t.Helper()
	cmd := exec.Command("node", "--experimental-strip-types", "--no-warnings", "host-go/fixtures/fakes.ts")
	cmd.Dir = Repo()
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadBytes('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("fakes.ts: %v", err)
	}
	var hello struct {
		Control     string
		Arcade      struct{ URL, Events string }
		Chaintracks struct{ Stream, Headers string }
	}
	if err := json.Unmarshal(line, &hello); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("fakes.ts said %q: %v", line, err)
	}
	f := &Fakes{Control: hello.Control, ArcadeURL: hello.Arcade.URL, EventsURL: hello.Arcade.Events,
		StreamURL: hello.Chaintracks.Stream, HeadersURL: hello.Chaintracks.Headers, cmd: cmd, stdin: stdin, client: &http.Client{Timeout: 30 * time.Second}}
	t.Cleanup(f.Close)
	return f
}

// Do runs one control op; the answer decoded into out (nil: dropped).
func (f *Fakes) Do(op string, args map[string]any, out any) error {
	m := map[string]any{"op": op}
	for k, v := range args {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	res, err := f.client.Post(f.Control, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		return fmt.Errorf("fakes %s: %s", op, body)
	}
	if out != nil {
		return json.Unmarshal(body, out)
	}
	return nil
}

func (f *Fakes) must(t testing.TB, op string, args map[string]any, out any) {
	t.Helper()
	if err := f.Do(op, args, out); err != nil {
		t.Fatal(err)
	}
}

// Mine: the fake chaintracks' chain, the regtest chain of n headers; their bytes.
func (f *Fakes) Mine(t testing.TB, n int) [][]byte {
	var r struct{ Headers []string }
	f.must(t, "mine", map[string]any{"n": n}, &r)
	out := make([][]byte, len(r.Headers))
	for i, h := range r.Headers {
		out[i], _ = hex.DecodeString(h)
	}
	return out
}

// Serve: how many headers the history endpoint offers.
func (f *Fakes) Serve(t testing.TB, count int) {
	f.must(t, "serve", map[string]any{"count": count}, nil)
}

// Stream: `data: <data>` to every open tip stream; how many there were.
func (f *Fakes) Stream(t testing.TB, data string) int {
	var r struct{ Streams int }
	f.must(t, "stream", map[string]any{"data": data}, &r)
	return r.Streams
}

// Emit: a status from the fake Arcade for txid; the event's id.
func (f *Fakes) Emit(t testing.TB, txid string, status map[string]any) string {
	var r struct{ ID string }
	f.must(t, "emit", map[string]any{"txid": txid, "status": status}, &r)
	return r.ID
}

// Mode: "ok" | "reject" | "busy".
func (f *Fakes) Mode(t testing.TB, mode string) { f.must(t, "mode", map[string]any{"mode": mode}, nil) }

// Answer: every post answered status with body (nil body: none set — the mode answers).
func (f *Fakes) Answer(t testing.TB, status int, body map[string]any) {
	if body == nil {
		f.must(t, "answer", map[string]any{"answer": nil}, nil)
		return
	}
	f.must(t, "answer", map[string]any{"answer": map[string]any{"status": status, "body": body}}, nil)
}

// Drop: the fake Arcade's SSE connections ended ("arcade"), or the tip streams ("chaintracks").
func (f *Fakes) Drop(t testing.TB, which string) {
	f.must(t, "drop", map[string]any{"which": which}, nil)
}

// State is what the fakes saw.
type State struct {
	Posts       []string
	PostHeaders []map[string]any
	Connects    []*string
	Gets        []string
	Streams     int
	Asked       []string
	Tips        int
	Txs         map[string]map[string]any
}

// Posts: what the fakes saw so far.
func (f *Fakes) Posts(t testing.TB) State {
	var s State
	f.must(t, "posts", nil, &s)
	return s
}

// Close stops the process.
func (f *Fakes) Close() {
	_ = f.Do("stop", nil, nil)
	_ = f.stdin.Close()
	done := make(chan struct{})
	go func() { _ = f.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = f.cmd.Process.Kill()
		<-done
	}
}
