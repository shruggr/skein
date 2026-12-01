// Package control is the host's control socket (src/host/control.ts): a Unix socket at $SKEIN_HOME/host.sock,
// mode 0600 — owner-only by file permissions, and no HTTP route leads to it. A running host listens on it so
// that a local command can reach the instances it already holds (a store has one kernel; a second process
// opening it would fork the log). One JSON line each way, one request:
//
//	{"op": "message", "handle": h, "request": "<base64>"}
//	     → {"ok": true, "entry": "<cid>", "status": n, "body": "<base64>"} | {"ok": false, "error": "…"}
//
// `request` is a request record the client signed in its own process (the `signed` scheme), its dag-cbor; the
// host hands it to the instance (messageLocal: CHECK then COMMIT) and signs nothing.
package control

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/internal/js"
	"github.com/shruggr/skein/host-go/wallet"
)

// Socket is the socket's name in $SKEIN_HOME.
const Socket = "host.sock"

// MaxLine: the longest request line (UTF-16 code units, as Node counts the text read so far): 64 MiB (an
// objects request carries a module whole, base64).
const MaxLine = 64 << 20

// Handler is what the socket's owner does with a request (the host: messageLocal): a signed request record
// for handle (its dag-cbor) → the entry and the answer; an error's text is the answer's `error`.
type Handler func(handle string, request []byte) (entry string, status int, body []byte, err error)

// Ops is what the socket's owner answers beside `message` (plan-go-host-g3-g5.md I.17 R-control): op is the line's
// `op` (a string, never "message"), line the whole line as parsed (numbers as json.Number). The answer: nil →
// {"ok": true}; a door.Obj → {"ok": true, …its fields}; anything else (a list) → {"ok": true, "result": …}; an
// error → {"ok": false, "error": its text}. An op the owner does not have answers ErrUnknownOp, so the line is
// refused exactly as a socket with no Ops refuses it.
type Ops func(op string, line map[string]any) (any, error)

// Want is Node's refusal of a line that is no `message` (control.ts requestOf).
const Want = `want {op: "message", handle, request}`

// ErrUnknownOp is an op nobody answers here: its text is Want, the socket's answer to any op but `message`.
var ErrUnknownOp = errors.New(Want)

// ErrNoRouter: no host answers on the socket (no socket, or one left by a host that is gone).
var ErrNoRouter = errors.New("no router answers on the control socket")

type listener struct {
	ln   net.Listener
	path string
	wg   sync.WaitGroup
}

// Listen listens on path (control.ts listenControl): a socket left by a host that is gone is replaced; one
// that answers is another host's, and this one refuses to start on it. more: the owner's other ops (nil: none —
// every op but `message` refused with Node's text, as control.ts).
func Listen(path string, h Handler, more Ops) (io.Closer, error) {
	if _, err := os.Lstat(path); err == nil {
		if answers(path) {
			return nil, errors.New(path + ": another router answers on it")
		}
		os.Remove(path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	l := &listener{ln: ln, path: path}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.wg.Add(1)
			go func() { defer l.wg.Done(); serveOne(c, h, more) }()
		}
	}()
	return l, nil
}

// Close stops listening and removes the socket file (closeControl).
func (l *listener) Close() error {
	err := l.ln.Close()
	os.Remove(l.path)
	return err
}

func answers(path string) bool {
	c, err := net.Dial("unix", path)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func reply(c net.Conn, v door.Obj) {
	c.Write(append(door.Stringify(v), '\n'))
	if u, ok := c.(*net.UnixConn); ok {
		u.CloseWrite()
	}
}

func failure(text string) door.Obj { return door.Obj{{K: "ok", V: false}, {K: "error", V: text}} }

func serveOne(c net.Conn, h Handler, more Ops) {
	defer c.Close()
	var buf []byte
	units, scanned := 0, 0 // the UTF-16 length of buf[:scanned] as decoded text
	chunk := make([]byte, 64<<10)
	for {
		n, err := c.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			if nl := bytes.IndexByte(buf, '\n'); nl >= 0 {
				handle, request, other, problem := requestOf(buf[:nl], more != nil)
				if other != nil {
					reply(c, answerOf(more(other["op"].(string), other)))
					return
				}
				if problem != "" {
					reply(c, failure(problem))
					return
				}
				entry, status, body, err := h(handle, request)
				if err != nil {
					reply(c, failure(err.Error()))
					return
				}
				reply(c, door.Obj{{K: "ok", V: true}, {K: "entry", V: entry}, {K: "status", V: status}, {K: "body", V: base64.StdEncoding.EncodeToString(body)}})
				return
			}
			for scanned < len(buf) {
				if !utf8.FullRune(buf[scanned:]) {
					break // a sequence the next read completes
				}
				r, size := utf8.DecodeRune(buf[scanned:])
				units++
				if r >= 0x10000 {
					units++
				}
				scanned += size
			}
			if units > MaxLine {
				reply(c, failure("request too long"))
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// answerOf: an Ops answer as its line.
func answerOf(v any, err error) door.Obj {
	if err != nil {
		return failure(err.Error())
	}
	a := door.Obj{{K: "ok", V: true}}
	switch x := v.(type) {
	case nil:
	case door.Obj:
		a = append(a, x...)
	default:
		a = append(a, door.KV{K: "result", V: x})
	}
	return a
}

// requestOf: a request line, checked (control.ts requestOf), with Node's refusal texts. withOps: a line naming
// another op (a string) is returned whole as other, for the owner's Ops.
func requestOf(line []byte, withOps bool) (handle string, request []byte, other map[string]any, problem string) {
	text := wallet.DecodeLossy(line)
	if len(line) >= 3 && line[0] == 0xEF && line[1] == 0xBB && line[2] == 0xBF {
		return "", nil, nil, "not JSON" // the text keeps its BOM: JSON.parse refuses it
	}
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return "", nil, nil, "not JSON"
	}
	if _, err := d.Token(); err != io.EOF {
		return "", nil, nil, "not JSON"
	}
	o, ok := v.(map[string]any)
	if ok && withOps {
		if op, isText := o["op"].(string); isText && op != "message" {
			return "", nil, o, ""
		}
	}
	if !ok || o["op"] != "message" {
		return "", nil, nil, Want
	}
	h, ok := o["handle"].(string)
	if !ok || h == "" {
		return "", nil, nil, "a message names its instance (handle)"
	}
	r, ok := o["request"].(string)
	if !ok {
		return "", nil, nil, "a message carries `request`: a signed request record's dag-cbor, base64"
	}
	return h, js.Base64(r), nil, ""
}

// Request sends one request to the host on path (control.ts controlRequest): ErrNoRouter when no host
// answers there; the answer's error as an error; else the entry and the answer.
func Request(path, handle string, request []byte, timeout time.Duration) (entry string, status int, body []byte, err error) {
	if _, err := os.Lstat(path); err != nil {
		return "", 0, nil, ErrNoRouter
	}
	c, err := net.Dial("unix", path)
	if err != nil {
		return "", 0, nil, ErrNoRouter
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))
	line := door.Stringify(door.Obj{{K: "op", V: "message"}, {K: "handle", V: handle}, {K: "request", V: base64.StdEncoding.EncodeToString(request)}})
	if _, err := c.Write(append(line, '\n')); err != nil {
		return "", 0, nil, err
	}
	all, err := io.ReadAll(bufio.NewReader(c))
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return "", 0, nil, errors.New(path + ": no answer in " + strconv.FormatInt(timeout.Milliseconds(), 10) + " ms")
		}
		return "", 0, nil, err
	}
	first, _, _ := bytes.Cut(all, []byte("\n"))
	var a struct {
		OK     bool    `json:"ok"`
		Entry  string  `json:"entry"`
		Status float64 `json:"status"`
		Body   string  `json:"body"`
		Error  *string `json:"error"`
	}
	if err := json.Unmarshal(first, &a); err != nil {
		return "", 0, nil, errors.New(path + ": a malformed answer")
	}
	if !a.OK {
		text := ""
		if a.Error != nil {
			text = *a.Error
		}
		return "", 0, nil, errors.New(text)
	}
	return a.Entry, int(a.Status), js.Base64(a.Body), nil
}
