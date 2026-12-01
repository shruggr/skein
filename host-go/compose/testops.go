package compose

// The test-only control ops (plan-go-host-g3-g5.md I.19): what skein's and Open Exchange's own reference tests
// reach in a Node host's process, offered by a Go host on its control socket so the same tests run against the
// shipped binary. One JSON line each way on $SKEIN_HOME/host.sock (control.Ops):
//
//	{"op": <name>, …fields}  →  {"ok": true, …answer} | {"ok": true, "result": [ … ]} (a list) | {"ok": false, "error"}
//
// Bytes are base64; records their dag-cbor, base64. Each op calls ONE public library method and nothing else.
//
// THEY ARE OFF unless the host's settings say SKEIN_TEST_CONTROL=on exactly (Config.TestControl, FromVars): then
// they are not registered at all — every one of them is answered as an op the socket does not have (control.Want,
// the answer to any op but `message`). They are reached only on the control socket (a Unix socket, mode 0600, its
// owner's); no HTTP route or libp2p protocol leads to them. Serve says so in one line when they are on.
//
// The ops that need the libp2p and sync wiring (catchup, p2p, p2p-*, sync-reconnect, frames, fault) are in
// testops_p2p.go (GHW).

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/control"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/imagesdefault"
)

// TestOps names the test-only ops this host answers when SKEIN_TEST_CONTROL=on (I.19, as built).
var TestOps = []string{"settled", "create", "headers", "routes", "holders", "submit", "local", "proof", "status", "event", "chain-tip", "hydrate", "forget-sessions"}

type testOp struct {
	fields map[string]string // field → kind ("string", "number", "strings", "on|off"); a "?" suffix: optional
	run    func(h *Host, a args) (any, error)
}

var testOps = map[string]testOp{
	"settled": {map[string]string{}, func(h *Host, a args) (any, error) {
		ctx := context.Background()
		if err := h.Host.Settled(ctx); err != nil {
			return nil, err
		}
		if h.Sync != nil {
			if err := h.Sync.Idle(ctx); err != nil {
				return nil, err
			}
		}
		if h.Broadcast != nil {
			return nil, h.Broadcast.Idle(ctx)
		}
		return nil, nil
	}},
	"create": {map[string]string{"handle": "string", "dir": "string", "owner": "string?", "topics": "strings?", "libp2p": "on|off?"}, func(h *Host, a args) (any, error) {
		handle := a.str("handle")
		dir, err := filepath.Abs(a.str("dir"))
		if err != nil {
			return nil, err
		}
		img, err := images.Named(imagesdefault.Source(), filepath.Dir(dir))(filepath.Base(dir))
		if err != nil {
			return nil, err
		}
		identity := h.Config.Keys.Identity(handle)
		f := hostdb.Fields{Store: &h.Config.Store, Identity: &identity}
		if t, ok := a.strs("topics"); ok && len(t) > 0 {
			s := string(door.Stringify(t))
			f.Topics = &s
		}
		if l, ok := a.opt("libp2p"); ok {
			f.Libp2p = &l
		}
		if _, err := h.DB.Add(handle, f); err != nil {
			return nil, err
		}
		owner, _ := a.opt("owner")
		if _, err := h.Host.BootRow(handle, img, owner, nil); err != nil {
			return nil, err
		}
		return door.Obj{{K: "identity", V: identity}}, nil
	}},
	"headers": {map[string]string{"raws": "strings", "at": "number"}, func(h *Host, a args) (any, error) {
		raws, err := a.bytesList("raws")
		if err != nil {
			return nil, err
		}
		at, err := a.int("at")
		if err != nil {
			return nil, err
		}
		return nil, h.Host.TakeHeaders(raws, at)
	}},
	"routes": {map[string]string{"handle": "string"}, func(h *Host, a args) (any, error) {
		l, err := h.Host.Hydrate(a.str("handle"))
		if err != nil {
			return nil, err
		}
		_, rows, err := l.Machine.Routes()
		if err != nil {
			return nil, err
		}
		out := make([]any, 0, len(rows))
		for _, r := range rows {
			j, err := cbor.EncodeDagJSON(r)
			if err != nil {
				return nil, err
			}
			var v any
			if err := json.Unmarshal(j, &v); err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}},
	"holders": {map[string]string{"txid": "string"}, func(h *Host, a args) (any, error) {
		l := h.Host.HoldersOf(a.str("txid"))
		if l == nil {
			l = []string{}
		}
		return l, nil
	}},
	"submit": {map[string]string{"handle": "string", "path": "string", "beef": "string"}, func(h *Host, a args) (any, error) {
		beef, err := a.bytes("beef")
		if err != nil {
			return nil, err
		}
		v := h.Host.SubmitBeef(a.str("handle"), a.str("path"), beef)
		o := door.Obj{{K: "verdict", V: v.Verdict}}
		if v.Reason != "" {
			o = append(o, door.KV{K: "reason", V: v.Reason})
		}
		if v.Code != "" {
			o = append(o, door.KV{K: "code", V: v.Code})
		}
		if v.Entry != nil {
			o = append(o, door.KV{K: "entry", V: cbor.CID(v.Entry).String()})
		}
		return o, nil
	}},
	"local": {map[string]string{"handle": "string", "record": "string"}, func(h *Host, a args) (any, error) {
		rec, err := a.bytes("record")
		if err != nil {
			return nil, err
		}
		entry, ans, err := h.Host.MessageLocal(a.str("handle"), rec)
		var refused *door.Refused
		if errors.As(err, &refused) {
			o := door.Obj{{K: "status", V: refused.Answer.Status}}
			if refused.Answer.Code != "" {
				o = append(o, door.KV{K: "code", V: refused.Answer.Code})
			}
			if refused.Answer.Reason != "" {
				o = append(o, door.KV{K: "reason", V: refused.Answer.Reason})
			}
			return append(o, door.KV{K: "body", V: ""}), nil
		}
		if err != nil && entry == nil {
			return nil, err
		}
		var o door.Obj
		if entry != nil {
			o = append(o, door.KV{K: "entry", V: cbor.CID(entry).String()})
		}
		return append(o, door.KV{K: "status", V: ans.Status}, door.KV{K: "body", V: base64.StdEncoding.EncodeToString(ans.Body)}), nil
	}},
	"proof": {map[string]string{"handle": "string", "proof": "string"}, func(h *Host, a args) (any, error) {
		p, err := a.record("proof")
		if err != nil {
			return nil, err
		}
		entry, err := h.Host.OfferProof(a.str("handle"), p)
		if err != nil {
			return nil, err
		}
		if entry == nil {
			return door.Obj{{K: "taken", V: false}}, nil
		}
		return door.Obj{{K: "taken", V: true}, {K: "entry", V: cbor.CID(entry).String()}}, nil
	}},
	"status": {map[string]string{"handle": "string", "body": "string"}, func(h *Host, a args) (any, error) {
		b, err := a.record("body")
		if err != nil {
			return nil, err
		}
		entry, err := h.Host.StatusRequest(a.str("handle"), b)
		if err != nil {
			return nil, err
		}
		return door.Obj{{K: "entry", V: cbor.CID(entry).String()}}, nil
	}},
	// event: Router.admitEvent (router.ts:585-592) → Host.AdmitEvent: an event from the host's own wiring (a deploy
	// BEEF, …), {event, name} through CHECK then COMMIT. event: the record's dag-cbor. Committed → {entry}; refused
	// (nothing written) → {refused: true, status, code?, reason?}, as `local` answers a refusal beside "ok".
	"event": {map[string]string{"handle": "string", "name": "string", "event": "string"}, func(h *Host, a args) (any, error) {
		ev, err := a.record("event")
		if err != nil {
			return nil, err
		}
		entry, err := h.Host.AdmitEvent(a.str("handle"), a.str("name"), ev)
		var refused *door.Refused
		if errors.As(err, &refused) {
			o := door.Obj{{K: "refused", V: true}, {K: "status", V: refused.Answer.Status}}
			if refused.Answer.Code != "" {
				o = append(o, door.KV{K: "code", V: refused.Answer.Code})
			}
			if refused.Answer.Reason != "" {
				o = append(o, door.KV{K: "reason", V: refused.Answer.Reason})
			}
			return o, nil
		}
		if err != nil {
			return nil, err
		}
		return door.Obj{{K: "entry", V: cbor.CID(entry).String()}}, nil
	}},
	"chain-tip": {map[string]string{"handle": "string?"}, func(h *Host, a args) (any, error) {
		// An instance's kernel answers the host chain's tip (wasm-kernel.ts:298: the instance's chainTip is the host's
		// holder's): with a handle, the instance loaded first (as ox-accept's hydrate(h).kernel.chainTip()), then HostTip.
		if handle, ok := a.opt("handle"); ok {
			if _, err := h.Host.Hydrate(handle); err != nil {
				return nil, err
			}
		}
		tip, err := h.Host.HostTip()
		if err != nil {
			return nil, err
		}
		if tip == nil {
			return nil, errors.New("no host chain")
		}
		return door.Obj{{K: "height", V: tip.Height}, {K: "hash", V: tip.Hash}, {K: "root", V: cbor.CID(tip.Root).String()}}, nil
	}},
	"hydrate": {map[string]string{"handle": "string"}, func(h *Host, a args) (any, error) {
		_, err := h.Host.Hydrate(a.str("handle"))
		return nil, err
	}},
	"forget-sessions": {map[string]string{"handle": "string"}, func(h *Host, a args) (any, error) {
		h.Front.Sessions().Forget(a.str("handle"))
		return nil, nil
	}},
}

// testOps: the control socket's other ops when the test ops are on — the host's (I.19), then the application's
// (Config.Ops), else an unknown op.
func (h *Host) testOps() control.Ops {
	return func(op string, line map[string]any) (any, error) {
		if t, ok := testOps[op]; ok {
			a, err := checked(op, t.fields, line)
			if err != nil {
				return nil, err
			}
			return t.run(h, a)
		}
		if h.Config.Ops != nil {
			return h.Config.Ops(op, line)
		}
		return nil, control.ErrUnknownOp
	}
}

// args: an op's line, its fields checked against the op's kinds.
type args struct {
	op   string
	line map[string]any
}

// checked: every field the op names of its kind (an optional one may be absent), and no other field.
func checked(op string, fields map[string]string, line map[string]any) (args, error) {
	keys := make([]string, 0, len(line))
	for k := range line {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := fields[k]; !ok && k != "op" {
			return args{}, fmt.Errorf("%s: no field %s", op, k)
		}
	}
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		kind, opt := strings.CutSuffix(fields[k], "?")
		v, ok := line[k]
		if !ok {
			if opt {
				continue
			}
			return args{}, fmt.Errorf("%s: %s missing", op, k)
		}
		if !ofKind(v, kind) {
			return args{}, fmt.Errorf("%s: %s is not %s", op, k, kind)
		}
	}
	return args{op: op, line: line}, nil
}

func ofKind(v any, kind string) bool {
	switch kind {
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "strings":
		l, ok := v.([]any)
		if !ok {
			return false
		}
		for _, x := range l {
			if _, ok := x.(string); !ok {
				return false
			}
		}
		return true
	case "on|off":
		return v == "on" || v == "off"
	case "before|after":
		return v == "before" || v == "after"
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "object": // an object of strings (p2p-fetch's headers)
		m, ok := v.(map[string]any)
		if !ok {
			return false
		}
		for _, x := range m {
			if _, ok := x.(string); !ok {
				return false
			}
		}
		return true
	}
	return false
}

func (a args) str(k string) string { s, _ := a.line[k].(string); return s }

func (a args) opt(k string) (string, bool) {
	s, ok := a.line[k].(string)
	return s, ok
}

func (a args) strs(k string) ([]string, bool) {
	l, ok := a.line[k].([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, len(l))
	for i, x := range l {
		out[i], _ = x.(string)
	}
	return out, true
}

func (a args) int(k string) (int64, error) {
	n, err := a.line[k].(json.Number).Int64()
	if err != nil {
		return 0, fmt.Errorf("%s: %s is not a whole number", a.op, k)
	}
	return n, nil
}

func (a args) bytes(k string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(a.str(k))
	if err != nil {
		return nil, fmt.Errorf("%s: %s is not base64", a.op, k)
	}
	return b, nil
}

func (a args) bytesList(k string) ([][]byte, error) {
	l, _ := a.strs(k)
	out := make([][]byte, len(l))
	for i, s := range l {
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("%s: %s is not base64", a.op, k)
		}
		out[i] = b
	}
	return out, nil
}

// record: a field's dag-cbor (base64), a map.
func (a args) record(k string) (map[string]any, error) {
	b, err := a.bytes(k)
	if err != nil {
		return nil, err
	}
	v, err := cbor.Decode(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %s is not dag-cbor", a.op, k)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: %s is not a record (a map)", a.op, k)
	}
	return m, nil
}
