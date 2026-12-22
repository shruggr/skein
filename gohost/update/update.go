// Package update works out the requests that update a running instance to an image: what an install
// writes, sent to the instance's own root rows. An update is no different from an install — the
// blocks are put in (`/kernel/objects`), then the facts an install states are stated by path: the
// heads (`/kernel/head`), the route rows (`/kernel/route`) and the grants (`/kernel/grant`).
//
// The planning is the kernel's: the image is made an instance in memory exactly as at a creation
// (boot.Maker.Create over store/mem, a throwaway key), so the app records, `requires`, handlers and
// collisions are those of a creation, and an image the kernel refuses is refused in its words. What
// that instance's first step put and its image record says is what is sent, all of it: each request
// states only a change, so what the instance has already changes nothing and any request may be sent
// again. The image the instance runs now (Of's oldImage), when it is given, says what to remove: a row
// or a grant it has and the new one does not.
//
// Nothing here holds a key or contacts anything: root's wallet signs and sends the bodies.
package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/wazero"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// Request: one request to the instance: POST Path with Body (dag-cbor).
type Request struct {
	Path string
	Body []byte
}

// Update: the requests, in the order they are sent, and what the images say that no request does.
type Update struct {
	Requests []Request
	Notes    []string
}

// Of: the update to the image folder newImage; oldImage the image folder the instance runs now, or ""
// (then nothing is removed). The order: the blocks, the grants added, the rows removed, the heads (the
// apps', then `main`), the rows added, the grants removed: new code never runs without its grants, and
// no row names a program not there yet.
func Of(ctx context.Context, newImage, oldImage string) (*Update, error) {
	is, err := plan(ctx, newImage)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", newImage, err)
	}
	was := &planned{}
	if oldImage != "" {
		if was, err = plan(ctx, oldImage); err != nil {
			return nil, fmt.Errorf("%s: %w", oldImage, err)
		}
	}
	u := &Update{}
	if err := u.objects(is.blocks); err != nil {
		return nil, err
	}
	for _, g := range is.grants {
		u.add("/kernel/grant", with("add", g))
	}
	for _, r := range was.routes {
		if !slices.ContainsFunc(is.routes, func(n map[string]any) bool { return samePath(n, r) }) {
			u.add("/kernel/route", map[string]any{"op": "remove", "row": r})
		}
	}
	for _, h := range is.heads {
		u.add("/kernel/head", map[string]any{"name": h.name, "tree": h.tree})
	}
	for _, r := range is.routes {
		u.add("/kernel/route", map[string]any{"op": "add", "row": r})
	}
	for _, g := range was.grants {
		if !slices.ContainsFunc(is.grants, func(n map[string]any) bool { return same(n, g) }) {
			u.add("/kernel/grant", with("remove", g))
		}
	}
	for _, h := range was.heads {
		if !slices.ContainsFunc(is.heads, func(n head) bool { return n.name == h.name }) {
			u.note("the head %s stays: the new image does not have it, and no route removes a head", h.name)
		}
	}
	switch {
	case oldImage == "" && len(is.defaults) > 0:
		u.note("the new image's defaults are not sent: no route changes an instance's defaults")
	case oldImage != "" && !same(is.defaults, was.defaults):
		u.note("the images' defaults differ, and the instance keeps the ones it has: no route changes an instance's defaults")
	}
	return u, nil
}

func (u *Update) add(path string, body map[string]any) {
	u.Requests = append(u.Requests, Request{path, dagcbor.MustEncode(body)})
}

func (u *Update) note(f string, args ...any) { u.Notes = append(u.Notes, fmt.Sprintf(f, args...)) }

// objects: the blocks as `/kernel/objects` requests, each body within a host's default limit
// (front.DefaultMaxBody); a block past it alone is a request of its own, and noted.
func (u *Update) objects(blocks []store.KV) error {
	const around = 32 // {"records": [ … ]}: the map, the key, the list's head
	var records []any
	size := around
	flush := func() {
		if len(records) > 0 {
			u.add("/kernel/objects", map[string]any{"records": records})
		}
		records, size = nil, around
	}
	for _, b := range blocks {
		c, err := cid.Cast(b.Key)
		if err != nil {
			return err
		}
		r, err := dagcbor.Encode(map[string]any{"cid": c, "bytes": b.Value})
		if err != nil {
			return err
		}
		if size+len(r) > front.DefaultMaxBody {
			flush()
		}
		if around+len(r) > front.DefaultMaxBody {
			u.note("the block %s is %d bytes: its request passes the host's default body limit (%d); the host needs a larger -max-body", c, len(b.Value), front.DefaultMaxBody)
		}
		records, size = append(records, dagcbor.Raw(r)), size+len(r)
	}
	flush()
	return nil
}

// Write: the bodies as numbered files in the folder dir (made when it is not there), then to out the
// notes and, for each request, the command that sends it as root.
func (u *Update) Write(dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, n := range u.Notes {
		fmt.Fprintln(out, "# "+n)
	}
	digits := max(2, len(fmt.Sprint(len(u.Requests))))
	for i, r := range u.Requests {
		f := filepath.Join(dir, fmt.Sprintf("%0*d-%s.cbor", digits, i+1, strings.TrimPrefix(r.Path, "/kernel/")))
		if err := os.WriteFile(f, r.Body, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "1sat authfetch POST <origin>%s --body-file %s\n", r.Path, f)
	}
	return nil
}

// ------------------------------------------------------------------ an image, planned

type head struct {
	name string
	tree cid.Cid
}

// planned: what an image installs, less what belongs to an instance's creation alone.
type planned struct {
	blocks   []store.KV // by CID
	heads    []head     // the apps' (`<app>/app`), by name, then `main`
	routes   []map[string]any
	grants   []map[string]any // each a `/kernel/grant` body without its op
	defaults map[string]any
}

const handle = "update"

// plan: the image folder made an instance in memory, and what its first step put and stated. Left out,
// as a creation's alone:
//   - the identity and the handle (the throwaway instance's), with the image record that holds them;
//   - the claim's row: a creation drops it when root is held from the start, and the instance updated
//     has a root, who signs these requests (the kernel refuses the row then);
//   - the kernel a creation adds to an image that carries none (boot.Config.Kernel): the app `kernel`
//     is not this image's (the image's tree, `main`, names the file as a creation's does, so its blob
//     is sent). An image that carries its own etc/kernel.wasm installs it as any app;
//   - the fuel compiler (`kernel/fuel`): the kernel's own statement at a first step, no image's;
//   - the first step's own blocks and the contents of its facts: the kernel makes a fact's content
//     when it states it.
func plan(ctx context.Context, image string) (*planned, error) {
	dir, err := filepath.Abs(image)
	if err != nil {
		return nil, err
	}
	quiet := slog.New(slog.DiscardHandler)
	rt := wazero.New(wazero.Options{})
	defer rt.Close()
	e, err := kernel.NewEngine(rt, fuelwasm.Bytes())
	if err != nil {
		return nil, err
	}
	st := &recorder{Engine: mem.New(), blocks: map[string][]byte{}}
	p, err := pool.New(pool.Config{Engine: e, Store: st, Size: 1, Log: quiet})
	if err != nil {
		return nil, err
	}
	defer p.Close()
	throwaway, err := ec.NewPrivateKey()
	if err != nil {
		return nil, err
	}
	ks, err := keys.Master(throwaway, "", 0, nil)
	if err != nil {
		return nil, err
	}
	m := boot.New(boot.Config{Pool: p, Store: st, Keys: ks, Log: quiet, Kernel: kernelwasm.Bytes()})
	if _, err := m.Create(ctx, handle, dir); err != nil {
		return nil, err
	}
	v, err := st.View(handle)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	first, ok, err := store.FirstStep(v)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("update: the planned instance has no first step")
	}
	record, _ := first.Arrival["image"].(cid.Cid)
	im, err := st.read(record)
	if err != nil {
		return nil, err
	}

	out := &planned{}
	out.defaults, _ = im["defaults"].(map[string]any)
	// The first step's own blocks, taken out: the image record, the thread's opening, the kernel's part
	// and its end's value, and what the step's facts hold, the heads' (the apps, the image's tree) kept.
	part, err := st.read(first.Kernel)
	if err != nil {
		return nil, err
	}
	if end, ok := part["end"].(map[string]any); ok {
		if done, ok := end["done"].(cid.Cid); ok {
			delete(st.blocks, done.KeyString())
		}
	}
	delete(st.blocks, record.KeyString())
	delete(st.blocks, first.Thread.KeyString())
	delete(st.blocks, first.Kernel.KeyString())
	for _, name := range first.Facts {
		if strings.HasPrefix(name, "kernel/head/") {
			continue
		}
		f, ok, err := store.Latest(v, name)
		if err != nil {
			return nil, err
		}
		if ok {
			delete(st.blocks, f.Record.KeyString())
		}
	}
	heads, _ := im["heads"].(map[string]any)
	if _, err := os.Stat(filepath.Join(dir, "etc", "kernel.wasm")); errors.Is(err, os.ErrNotExist) {
		if err := st.dropApp(heads["kernel/app"]); err != nil {
			return nil, err
		}
		delete(heads, "kernel/app")
	} else if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(heads)) {
		out.heads = append(out.heads, head{name, heads[name].(cid.Cid)})
	}
	out.heads = append(out.heads, head{"main", im["tree"].(cid.Cid)})
	for _, k := range slices.Sorted(maps.Keys(st.blocks)) {
		out.blocks = append(out.blocks, store.KV{Key: []byte(k), Value: st.blocks[k]})
	}

	for _, r := range im["routes"].([]any) {
		if row := r.(map[string]any); row["handler"] != "kernel.claim" {
			out.routes = append(out.routes, row)
		}
	}
	each := func(field string, f func(k string, v any)) {
		m, _ := im[field].(map[string]any)
		for _, k := range slices.Sorted(maps.Keys(m)) {
			f(k, m[k])
		}
	}
	each("grants", func(role string, ks any) {
		for _, k := range ks.([]any) {
			out.grants = append(out.grants, map[string]any{"role": role, "principal": k})
		}
	})
	each("calls", func(caller string, by any) {
		callees := by.(map[string]any)
		for _, callee := range slices.Sorted(maps.Keys(callees)) {
			for _, name := range callees[callee].([]any) {
				out.grants = append(out.grants, map[string]any{"calls": map[string]any{"caller": caller, "callee": callee, "name": name}})
			}
		}
	})
	each("services", func(caller string, ss any) {
		for _, s := range ss.([]any) {
			out.grants = append(out.grants, map[string]any{"service": map[string]any{"caller": caller, "service": s}})
		}
	})
	return out, nil
}

// with: a grant's body with its op.
func with(op string, g map[string]any) map[string]any {
	out := maps.Clone(g)
	out["op"] = op
	return out
}

// same: two values of one encoding.
func same(a, b map[string]any) bool {
	return bytes.Equal(dagcbor.MustEncode(a), dagcbor.MustEncode(b))
}

// samePath: two rows of one name (`kernel/route/path|prefix/<path>`): an add of the one replaces the
// other.
func samePath(a, b map[string]any) bool {
	pa, _ := a["prefix"].(bool)
	pb, _ := b["prefix"].(bool)
	return a["path"] == b["path"] && pa == pb
}

// recorder: a store whose writers' blocks are kept as they are put, by CID (the boot's one write).
type recorder struct {
	store.Engine
	mu     sync.Mutex
	blocks map[string][]byte
}

func (r *recorder) Writer(set string) (store.Writer, error) {
	w, err := r.Engine.Writer(set)
	return &recording{w, r}, err
}

type recording struct {
	store.Writer
	r *recorder
}

func (w *recording) Put(c, data []byte) error {
	w.r.mu.Lock()
	w.r.blocks[string(c)] = bytes.Clone(data)
	w.r.mu.Unlock()
	return w.Writer.Put(c, data)
}

// read: a recorded dag-cbor map.
func (r *recorder) read(c cid.Cid) (map[string]any, error) {
	b, ok := r.blocks[c.KeyString()]
	if !ok {
		return nil, fmt.Errorf("update: the block %s was not put", c)
	}
	return dagcbor.Map(b)
}

// dropApp: the app record's block, its program records' and their modules' taken out.
func (r *recorder) dropApp(record any) error {
	c, ok := record.(cid.Cid)
	if !ok {
		return errors.New("update: the planned instance has no app kernel")
	}
	app, err := r.read(c)
	if err != nil {
		return err
	}
	delete(r.blocks, c.KeyString())
	for _, p := range app["programs"].(map[string]any) {
		pc := p.(cid.Cid)
		prog, err := r.read(pc)
		if err != nil {
			return err
		}
		delete(r.blocks, pc.KeyString())
		delete(r.blocks, prog["code"].(map[string]any)["wasm"].(cid.Cid).KeyString())
	}
	return nil
}
