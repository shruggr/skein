// Package boot makes instances (step1-plan.md WP-H5, wp/H5-plan.md). Making an instance from app
// folders is ONE kernel operation, skein_boot (wp/K6b-build.md): the kernel reads the image's files,
// applies skein's install rules, writes the instance and answers what it made. The host only walks
// the folders, hands the kernel their files (a read-only source over the disk), maps an install
// entry the kernel asks for to a folder, writes its own record of the made instance, and clears a
// set a failed boot or a crash left without a record.
//
// The host here reads no manifest and no etc/apps.json, decides nothing about which files count or
// which entries are inside the image, and checks no rule about a handle, a network or a domain: the
// kernel does all of that and its refusal is passed on as given.
//
// What a made instance leaves: the kernel's writes to the set named by the handle (its two saves),
// then the host record i<handle> whose value is the kernel's answer bytes as given. A set without
// that record is not an instance.
package boot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/keys"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// DefaultNode is the node's handle when Config.Node is empty.
const DefaultNode = "chain"

var (
	// ErrExists: the handle already names an instance (it has an i<handle> record).
	ErrExists = errors.New("boot: the instance exists")
	// ErrCreating: another Create of the same handle is running in this process.
	ErrCreating = errors.New("boot: the instance is being created")
	// ErrNodeWithoutChain: the node's handle was given an image that installs no app chain (the
	// kernel answered own_chain false); what it booted has been cleared.
	ErrNodeWithoutChain = errors.New("boot: the node's image must install the chain app (the made instance has none); not made")
	// ErrAskedAgain: the kernel answered a second need after every entry it named was given (a
	// kernel defect guard; a need writes nothing).
	ErrAskedAgain = errors.New("boot: the kernel asked again for install entries")
	// ErrKey: the instance key could not be had for the handle (in master mode go-sdk refuses an
	// empty key ID or one over 800 bytes); asked before the kernel.
	ErrKey = errors.New("boot: the instance key")
)

// Config: what a Maker uses. Domain and Network are the install's settings, passed to the kernel as
// given (Network "" is left out of the args); Node is the node's handle (the same setting the store
// was opened with).
type Config struct {
	Pool    *pool.Pool
	Store   store.Engine
	Keys    *keys.Keys
	Domain  string
	Network string
	Node    string // "" → DefaultNode
	Log     *slog.Logger
}

// Instance: a made instance, as its i<handle> record (the kernel's answer) says.
type Instance struct {
	Handle   string
	Entry    cid.Cid
	Genesis  cid.Cid
	Tree     cid.Cid
	Apps     []string
	OwnChain bool
}

// Maker makes instances. Safe for concurrent use.
type Maker struct {
	c Config

	mu       sync.Mutex
	creating map[string]struct{}
}

// New: a Maker. Pool, Store and Keys are required.
func New(c Config) *Maker {
	if c.Node == "" {
		c.Node = DefaultNode
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return &Maker{c: c, creating: map[string]struct{}{}}
}

// Node: the node's handle.
func (m *Maker) Node() string { return m.c.Node }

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

// Create makes the instance handle from the image folder (an absolute path). An install entry the
// kernel asks for is the folder the entry's text names, taken relative to the image folder (as is
// when absolute). The answer is the made Instance, or: ErrExists, ErrCreating, ErrNodeWithoutChain,
// a *FolderError, the kernel's *kernel.Refusal as given (a rule's text, or "boot: <Error>" when a
// save failed), or another error (the store, the keys, a dead kernel). Whatever the answer, a set
// the attempt left with a state pointer and no record has been deleted again.
func (m *Maker) Create(ctx context.Context, handle, image string) (Instance, error) {
	if !filepath.IsAbs(image) {
		return Instance{}, &FolderError{image, "the image folder must be an absolute path"}
	}
	if !m.claim(handle) {
		return Instance{}, fmt.Errorf("%w: %q", ErrCreating, handle)
	}
	defer m.unclaim(handle)

	if _, ok, err := m.c.Store.Record(store.InstanceKey(handle)); err != nil {
		return Instance{}, err
	} else if ok {
		return Instance{}, fmt.Errorf("%w: %q", ErrExists, handle)
	}
	if err := m.clearLeftover(handle); err != nil {
		return Instance{}, err
	}
	ans, err := m.boot(ctx, handle, image)
	if err == nil {
		var in Instance
		if in, err = decode(handle, ans); err == nil {
			if handle == m.c.Node && !in.OwnChain {
				err = fmt.Errorf("%w: %q", ErrNodeWithoutChain, handle)
			} else if err = m.c.Store.PutRecords(store.KV{Key: store.InstanceKey(handle), Value: ans}); err == nil {
				return in, nil
			}
		}
	}
	if cerr := m.clearLeftover(handle); cerr != nil {
		m.c.Log.Error("boot: clearing a set left without a record", "handle", handle, "err", cerr)
	}
	return Instance{}, err
}

// boot: walk the image, call skein_boot; on a need, walk the entries asked for and call once more.
// Returns the kernel's MADE answer bytes.
func (m *Maker) boot(ctx context.Context, handle, image string) ([]byte, error) {
	identity, err := m.identity(ctx, handle)
	if err != nil {
		return nil, err
	}
	src := newSource()
	files, err := src.walk(image)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	args := map[string]any{
		"image":    files,
		"apps":     map[string]any{},
		"identity": identity,
		"handle":   handle,
		"domain":   m.c.Domain,
		"time":     []any{now.Unix(), int64(now.Nanosecond())},
	}
	if m.c.Network != "" {
		args["network"] = m.c.Network
	}
	for call := 0; ; call++ {
		b, err := dagcbor.Encode(args)
		if err != nil {
			return nil, err
		}
		ans, err := m.c.Pool.Boot(ctx, handle, src, b)
		if err != nil {
			return nil, err
		}
		need, err := needOf(ans)
		if err != nil {
			return nil, err
		}
		if need == nil {
			return ans, nil
		}
		if call > 0 {
			return nil, fmt.Errorf("%w: %q", ErrAskedAgain, need)
		}
		apps := map[string]any{}
		for _, e := range need {
			l, err := src.walk(entryFolder(image, e))
			if err != nil {
				return nil, err
			}
			apps[e] = l
		}
		args["apps"] = apps
	}
}

// identity: the instance key's public key, 33 bytes compressed (keys, H4). Only this goes to the
// kernel; no private key is written anywhere.
func (m *Maker) identity(ctx context.Context, handle string) ([]byte, error) {
	w, err := m.c.Keys.Wallet(handle)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKey, err)
	}
	r, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKey, err)
	}
	return r.PublicKey.Compressed(), nil
}

// entryFolder: the folder an install entry's text names — a filesystem act only.
func entryFolder(image, e string) string {
	if filepath.IsAbs(e) {
		return filepath.Clean(e)
	}
	return filepath.Join(image, e)
}

// clearLeftover: a set with a state pointer and no i<handle> record is what a failed boot or a crash
// before the record left; it is not an instance and is deleted. Nothing else is ever deleted: a set
// without a state pointer is not touched (the header holder's set, host/chain, keeps its record
// under another pointer name).
func (m *Maker) clearLeftover(handle string) error {
	if _, ok, err := m.c.Store.Record(store.InstanceKey(handle)); err != nil || ok {
		return err
	}
	w, err := m.c.Store.Writer(handle)
	if err != nil {
		return err
	}
	if _, ok, err := w.Pointer("state"); err != nil || !ok {
		return err
	}
	return m.c.Store.DeleteSet(handle)
}

// needOf: the entries of a {need: [...]} answer; nil for any other answer.
func needOf(ans []byte) ([]string, error) {
	f, err := dagcbor.Fields(ans)
	if err != nil {
		return nil, fmt.Errorf("boot: the kernel's answer: %w", err)
	}
	raw, ok := f["need"]
	if !ok {
		return nil, nil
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

// decode: an i<handle> record (the kernel's MADE answer) as an Instance.
func decode(handle string, b []byte) (Instance, error) {
	v, err := dagcbor.Map(b)
	if err != nil {
		return Instance{}, fmt.Errorf("boot: the record of %q: %w", handle, err)
	}
	in := Instance{Handle: handle}
	bad := func(f string) (Instance, error) {
		return Instance{}, fmt.Errorf("boot: the record of %q: %s", handle, f)
	}
	var ok bool
	if in.Entry, ok = v["entry"].(cid.Cid); !ok {
		return bad("entry")
	}
	if in.Genesis, ok = v["genesis"].(cid.Cid); !ok {
		return bad("genesis")
	}
	if in.Tree, ok = v["tree"].(cid.Cid); !ok {
		return bad("tree")
	}
	if in.OwnChain, ok = v["own_chain"].(bool); !ok {
		return bad("own_chain")
	}
	apps, ok := v["apps"].([]any)
	if !ok {
		return bad("apps")
	}
	in.Apps = make([]string, 0, len(apps))
	for _, a := range apps {
		s, ok := a.(string)
		if !ok {
			return bad("apps")
		}
		in.Apps = append(in.Apps, s)
	}
	return in, nil
}

// List: every instance (every i… record), in handle byte order.
func (m *Maker) List() ([]Instance, error) {
	var out []Instance
	err := m.c.Store.ScanRecords([]byte{'i'}, func(k, v []byte) error {
		in, err := decode(string(k[1:]), v)
		if err != nil {
			return err
		}
		out = append(out, in)
		return nil
	})
	return out, err
}

// Get: the instance handle, if it is one.
func (m *Maker) Get(handle string) (Instance, bool, error) {
	v, ok, err := m.c.Store.Record(store.InstanceKey(handle))
	if err != nil || !ok {
		return Instance{}, false, err
	}
	in, err := decode(handle, v)
	return in, err == nil, err
}
