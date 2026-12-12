// Package boot makes instances (step1-plan.md WP-H5, wp/H5-plan.md). Making an instance from app
// folders is ONE kernel call, the {image} arrival (plan-ka-stage5 C-2, pool.Pool.Image): the kernel
// reads the image's files, applies skein's install rules and builds the instance's first step; the
// pool writes what it put and that step in one write. The host only walks the folders, hands the
// kernel their files (the call's given read side) and maps an install entry the kernel asks for to
// a folder.
//
// The host here reads no manifest and no etc/apps.json, decides nothing about which files count or
// which entries are inside the image, and checks no rule about a handle, a network or a domain: the
// kernel does all of that and its refusal is passed on as given.
//
// The kernel (plan-ka-kernelcode 2.3): the image's `etc/kernel.wasm` is the kernel the instance starts
// with, made the app `kernel` by the kernel's install rules and stated as `kernel/code` by its first
// step. An image that carries none gets the host's shipped kernel (Config.Kernel) added as that file,
// the way `granted` adds a changed etc/config.json. That is the one image file the host reads.
//
// What a made instance leaves: ONE write to the set named by the handle (none when the boot fails),
// its first step settled in it: a set with a settled step is a made
// instance (Made, store.Made), and there is no half-made one. The host writes nothing of its own: which instances
// run is the host's (the stock host's from its host instance's facts; a product's from its program).
package boot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

var (
	// ErrExists: the handle already names an instance (its set has a settled step: Made).
	ErrExists = errors.New("boot: the instance exists")
	// ErrNoInstance: the handle names no instance here (not Made): the host's stop and start of an
	// instance (BUILD-host H5) answer it.
	ErrNoInstance = errors.New("boot: no such instance")
	// ErrCreating: another Create of the same handle is running in this process.
	ErrCreating = errors.New("boot: the instance is being created")
	// ErrAskedAgain: the kernel answered a second need after every entry it named was given (a
	// kernel defect guard; a need writes nothing).
	ErrAskedAgain = errors.New("boot: the kernel asked again for install entries")
	// ErrNoKernel: the image carries no etc/kernel.wasm and this host adds none (Config.Kernel nil):
	// nothing to run the boot with (plan-ka-kernelcode 3.2).
	ErrNoKernel = errors.New("boot: the image names no kernel and this host adds none")
	// ErrKey: the instance key could not be had for the handle (in master mode go-sdk refuses an
	// empty key ID or one over 800 bytes); asked before the kernel.
	ErrKey = errors.New("boot: the instance key")
)

// Config: what a Maker uses.
type Config struct {
	Pool  *pool.Pool
	Store store.Engine
	Keys  *keys.Keys
	Log   *slog.Logger
	// Booted: told of every instance Make made, before Make returns (the host: it runs now). Nil:
	// nothing told.
	Booted func(Instance)
	// Kernel: the host's shipped kernel, added as etc/kernel.wasm to an image's files that carry none
	// (plan-ka-kernelcode A1). Nil: nothing added.
	Kernel []byte
}

// Instance: a made instance: its handle and the apps its first step installed (Apps).
type Instance struct {
	Handle string
	Apps   []string
}

// Maker makes instances. Safe for concurrent use.
type Maker struct {
	c Config

	mu       sync.Mutex
	creating map[string]struct{}
}

// New: a Maker. Pool, Store and Keys are required.
func New(c Config) *Maker {
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return &Maker{c: c, creating: map[string]struct{}{}}
}

// claim: the handle is being created by this call; false if another call holds it.
func (m *Maker) claim(h string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.creating[h]; ok {
		return false
	}
	m.creating[h] = struct{}{}
	return true
}

func (m *Maker) unclaim(h string) {
	m.mu.Lock()
	delete(m.creating, h)
	m.mu.Unlock()
}

// Create makes the instance handle from the image folder (an absolute path): Make over Folder(image).
func (m *Maker) Create(ctx context.Context, handle, image string) (Instance, error) {
	return m.CreateGranting(ctx, handle, image, nil)
}

// CreateGranting: Create, with grants (Make).
func (m *Maker) CreateGranting(ctx context.Context, handle, image string, grants map[string][]string) (Instance, error) {
	im, err := Folder(image)
	if err != nil {
		return Instance{}, err
	}
	return m.Make(ctx, handle, im, grants)
}

// Make makes the instance handle from the image im — the one boot path: a folder on disk is
// Folder's, the stock host's own image is embedded (gohost/hostimage). An install entry the kernel
// asks for is the folder the entry's text names, taken relative to the image folder (Image). grants
// are added to the image's etc/config.json as the kernel reads it ({role: [identity key hex, …]},
// each key added to the role's list when not in it already; the file made when the image has none);
// the folder is not written: the kernel is handed the changed file in its place. The host grants
// root this way to the key that signed a create of its host instance (design section 8; STATUS.md,
// 2026-11-14: "A host MAY write the grant at creation"). The answer is the made Instance, or:
// ErrExists, ErrCreating, a *FolderError, the kernel's *kernel.Refusal as given (a rule's text, or
// "boot: <Error>" when a save failed), or another error (the store, the keys, a dead kernel). A
// refused or failed boot wrote nothing (the kernel's one write).
func (m *Maker) Make(ctx context.Context, handle string, im Image, grants map[string][]string) (Instance, error) {
	if !m.claim(handle) {
		return Instance{}, fmt.Errorf("%w: %q", ErrCreating, handle)
	}
	defer m.unclaim(handle)

	if made, err := m.Made(handle); err != nil {
		return Instance{}, err
	} else if made {
		return Instance{}, fmt.Errorf("%w: %q", ErrExists, handle)
	}
	in, err := m.boot(ctx, handle, im, grants)
	if err != nil {
		return Instance{}, err
	}
	if m.c.Booted != nil {
		m.c.Booted(in)
	}
	return in, nil
}

// Made: whether handle is a made instance here (its set holds a settled step: store.Made).
func (m *Maker) Made(handle string) (bool, error) {
	w, err := m.c.Store.Writer(handle)
	if err != nil {
		return false, err
	}
	return store.Made(w)
}

// boot: walk the image and hand the kernel the {image} arrival (pool.Pool.Image): the walked blobs and
// the boot input object {image, apps, identity, handle} as the call's given read side, by their
// CIDs; the kernel puts what its plan names. A 200 {need: [...]}: walk those entries, a new input
// object, call once more. Returns the instance made, read from its first step.
func (m *Maker) boot(ctx context.Context, handle string, im Image, grants map[string][]string) (Instance, error) {
	identity, err := m.identity(ctx, handle)
	if err != nil {
		return Instance{}, err
	}
	src := newSource()
	files, err := src.walk(im, im.Root)
	if err != nil {
		return Instance{}, err
	}
	if len(grants) > 0 {
		if files, err = granted(src, im, files, grants); err != nil {
			return Instance{}, err
		}
	}
	files, kern, err := m.withKernel(src, files)
	if err != nil {
		return Instance{}, err
	}
	now := time.Now()
	input := map[string]any{
		"image":    files,
		"apps":     map[string]any{},
		"identity": identity,
		"handle":   handle,
	}
	for call := 0; ; call++ {
		given, in, err := src.given(input)
		if err != nil {
			return Instance{}, err
		}
		e, err := m.c.Pool.Image(ctx, handle, kern, given, in, now)
		if err != nil {
			return Instance{}, err
		}
		if e.Wrote {
			return m.made(handle)
		}
		need, err := needOf(e.Response)
		if err != nil {
			return Instance{}, err
		}
		if call > 0 {
			return Instance{}, fmt.Errorf("%w: %q", ErrAskedAgain, need)
		}
		apps := map[string]any{}
		for _, e := range need {
			l, err := src.walk(im, im.entry(e))
			if err != nil {
				return Instance{}, err
			}
			apps[e] = l
		}
		input["apps"] = apps
	}
}

// made: the instance the boot wrote, read from its first step — on a view of the store, not the
// pool's (the host runs the instance only once it is made: Pool.View refuses it until then).
func (m *Maker) made(handle string) (Instance, error) {
	v, err := m.c.Store.View(handle)
	if err != nil {
		return Instance{}, err
	}
	defer v.Close()
	first, ok, err := store.FirstStep(v)
	if err != nil {
		return Instance{}, err
	}
	if !ok {
		return Instance{}, errors.New("boot: the written instance has no first step")
	}
	return Instance{Handle: handle, Apps: Apps(first)}, nil
}

// Apps: the apps a first step installed — its `kernel/head/<app>/app` facts, one per app the image
// installed (kernel-zig/src/boot_rules.zig), the app `kernel` among them when the image carried a kernel
// (plan-ka-kernelcode K-N4; the chain instance's image has no other), sorted.
func Apps(first store.SettledStep) []string {
	apps := []string{}
	for _, name := range first.Facts {
		if head, ok := strings.CutPrefix(name, "kernel/head/"); ok {
			if app, ok := strings.CutSuffix(head, "/app"); ok {
				apps = append(apps, app)
			}
		}
	}
	slices.Sort(apps)
	return apps
}

// configPath: the image file the kernel reads an instance's defaults and grants from.
const configPath = "etc/config.json"

// granted: the walked image's file list with etc/config.json replaced by one whose `grants` carry
// grants too (every other field as the image's file has it).
func granted(src *source, im Image, files []any, grants map[string][]string) ([]any, error) {
	conf := map[string]json.RawMessage{}
	p := path.Join(im.Root, configPath)
	disk := im.show(p)
	if b, err := fs.ReadFile(im.FS, p); err == nil {
		if err := json.Unmarshal(b, &conf); err != nil {
			return nil, &FolderError{disk, "not a JSON object: " + err.Error()}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, &FolderError{disk, err.Error()}
	}
	have := map[string][]string{}
	if g, ok := conf["grants"]; ok {
		if err := json.Unmarshal(g, &have); err != nil {
			return nil, &FolderError{disk, "grants is not {<role>: [<key>, …]}: " + err.Error()}
		}
	}
	for role, ks := range grants {
		for _, k := range ks {
			if !slices.Contains(have[role], k) {
				have[role] = append(have[role], k)
			}
		}
	}
	g, err := json.Marshal(have)
	if err != nil {
		return nil, err
	}
	conf["grants"] = g
	b, err := json.Marshal(conf)
	if err != nil {
		return nil, err
	}
	c, err := src.addBytes(b)
	if err != nil {
		return nil, err
	}
	return place(files, map[string]any{"path": configPath, "mode": "100644", "blob": c}), nil
}

// kernelPath: the image file that holds the kernel the instance starts with (plan-ka-kernelcode 2.3).
const kernelPath = "etc/kernel.wasm"

// withKernel: the walked image's file list with the host's shipped kernel (Config.Kernel) added as
// etc/kernel.wasm when the image carries none, and the kernel's bytes: the code that runs the {image}
// call (pool.Pool.Image). ErrNoKernel: the image carries none and this host adds none.
func (m *Maker) withKernel(src *source, files []any) ([]any, []byte, error) {
	for _, f := range files {
		fm := f.(map[string]any)
		if p, _ := fm["path"].(string); p == kernelPath {
			c, _ := fm["blob"].(cid.Cid)
			obj, ok, err := src.Get(c.Bytes())
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				return nil, nil, fmt.Errorf("boot: %s is not walked", kernelPath)
			}
			return files, obj[bytes.IndexByte(obj, 0)+1:], nil
		}
	}
	if m.c.Kernel == nil {
		return nil, nil, ErrNoKernel
	}
	c, err := src.addBytes(m.c.Kernel)
	if err != nil {
		return nil, nil, err
	}
	return place(files, map[string]any{"path": kernelPath, "mode": "100644", "blob": c}), m.c.Kernel, nil
}

// place: files with entry in its path's place in the walk's order, replacing a file of that path.
func place(files []any, entry map[string]any) []any {
	at := entry["path"].(string)
	out := make([]any, 0, len(files)+1)
	placed := false
	for _, f := range files {
		p, _ := f.(map[string]any)["path"].(string)
		switch {
		case placed:
		case p == at:
			out, placed = append(out, entry), true
			continue
		case p > at: // none in the image: in its place in the walk's order
			out, placed = append(out, entry), true
		}
		out = append(out, f)
	}
	if !placed {
		out = append(out, entry)
	}
	return out
}

// identity: the instance key's public key, 33 bytes compressed (keys, H4). Only this goes to the
// kernel; no private key is written anywhere.
func (m *Maker) identity(ctx context.Context, handle string) ([]byte, error) {
	id, err := m.c.Keys.Identity(handle)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKey, err)
	}
	return id, nil
}

// needOf: the entries of the kernel's 200 {need: [...]} response; any other response is the
// kernel's refusal (*kernel.Refusal with its body).
func needOf(r *kernel.Response) ([]string, error) {
	if r == nil {
		return nil, errors.New("boot: the kernel wrote nothing and answered nothing")
	}
	if r.Status != 200 {
		return nil, &kernel.Refusal{Text: string(r.Body)}
	}
	f, err := dagcbor.Fields(r.Body)
	if err != nil {
		return nil, fmt.Errorf("boot: the kernel's answer: %w", err)
	}
	raw, ok := f["need"]
	if !ok {
		return nil, errors.New("boot: the kernel's 200 names no need")
	}
	v, err := dagcbor.Decode(raw)
	if err != nil {
		return nil, err
	}
	l, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("boot: the kernel's need is not a list")
	}
	out := make([]string, 0, len(l))
	for _, x := range l {
		s, ok := x.(string)
		if !ok {
			return nil, fmt.Errorf("boot: the kernel's need holds a non-text entry")
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("boot: the kernel's need is empty")
	}
	return out, nil
}
