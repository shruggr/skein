package host

// THE HOST INSTANCE (design section 8). A home's first start boots it as the genesis (from the image
// embedded in the binary, gohost/hostimage, or Config.HostImage): its image carries the claim row, so
// it is born unclaimed and whoever claims it is root. Create, stop, start and remove are signed
// requests to it; its host app states ONE fact per handle, `host/instance/<handle>` {handle, state:
// running | stopped | removed, image, root, at, request}; list and "which instances is this key root
// of" are its reads. The host follows those facts and makes the hosting match them:
//
//   running   the instance made when it is not (from the configured image the fact names, Config.Images,
//             born with root = the fact's root: the key that signed the create), started when stopped
//   stopped   made when it is not, then stopped (stopped.go)
//   removed   its set deleted (memberships, pointers, keys) and its records; the handle free. Block
//             bytes stay (no collector).
//
// Every action is a function of the latest fact and what the store holds, so it is done at most once
// and again only when undone: the start reads the facts WHOLE (after the host instance's Recover,
// before any other instance's) and applies them; after the start, the host instance's emit and
// `failed` notices on the pool's one sink wake a loop that reads them whole again and applies them. A
// fact whose action a crash cut off is finished by the next start. A home holding instances and no
// host instance is refused (a home is replaced, never converted). The host instance itself is never
// stopped or removed (its app refuses the requests; the in-process calls refuse it too).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/follow"
	"github.com/shruggr/skein/gohost/hostimage"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// DefaultHostInstance: the host instance's handle when Config.HostInstance names none.
const DefaultHostInstance = "host"

// InstanceFacts: the prefix of the host app's one fact per handle.
const InstanceFacts = "host/instance/"

// The states a fact gives.
const (
	StateRunning = "running"
	StateStopped = "stopped"
	StateRemoved = "removed"
)

var (
	// ErrNoHostInstance: a home that holds instances and no host instance (Config.HostInstance).
	ErrNoHostInstance = errors.New("host: the home holds instances and no host instance")
	// ErrHostInstance: the host instance itself stopped or removed.
	ErrHostInstance = errors.New("host: the host instance is not stopped or removed")
	// ErrImage: a fact names an image this host is not configured with (Config.Images).
	ErrImage = errors.New("host: an image this host is not configured with")
)

// hostFact: one handle's latest fact.
type hostFact struct {
	handle, state, image, root string
}

// hostImage: the image the host instance is booted from.
func (h *Host) hostImage() (boot.Image, error) {
	if h.c.HostImage == "" {
		return hostimage.Image(), nil
	}
	return boot.Folder(h.c.HostImage)
}

// startHosting: the start's part (before every other instance is recovered): the host instance booted
// on a fresh home (refused on a home with instances and none), else recovered; its facts read whole and
// applied. made: the instances made here (they have had their start: no Recover).
func (h *Host) startHosting(ctx context.Context, handles []string) (made map[string]bool, err error) {
	hi := h.hostHandle
	made = map[string]bool{}
	if !slices.Contains(handles, hi) {
		if len(handles) > 0 {
			return nil, fmt.Errorf("%w %q (%d instances: %s): a home is replaced, never converted", ErrNoHostInstance, hi, len(handles), strings.Join(handles, ", "))
		}
		im, err := h.hostImage()
		if err != nil {
			return nil, fmt.Errorf("host: the host instance's image: %w", err)
		}
		if _, err := h.m.Make(ctx, hi, im, nil); err != nil {
			return nil, fmt.Errorf("host: booting the host instance %q: %w", hi, err)
		}
		made[hi] = true
		h.log.Info("host: the host instance booted", "handle", hi)
	} else {
		if h.Stopped(hi) {
			return nil, fmt.Errorf("%w: %q is recorded stopped", ErrHostInstance, hi)
		}
		if err := h.p.Recover(ctx, hi); err != nil {
			return nil, fmt.Errorf("host: not started: Recover failed for the host instance %s: %w", hi, err)
		}
		made[hi] = true // recovered: not again
	}
	facts, err := h.readFacts(ctx)
	if err != nil {
		return nil, fmt.Errorf("host: reading the host instance's facts: %w", err)
	}
	for _, f := range facts {
		ok, err := h.applyAtStart(ctx, f)
		if err != nil {
			h.log.Warn("host: a host instance fact not applied", "handle", f.handle, "state", f.state, "error", err)
		}
		if ok {
			made[f.handle] = true
		}
	}
	return made, nil
}

// readFacts: the host instance's latest fact of every handle, in handle order.
func (h *Host) readFacts(ctx context.Context) ([]hostFact, error) {
	var out []hostFact
	err := h.p.View(ctx, h.hostHandle, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"prefix": InstanceFacts, "latest": true})
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("events: %s", r.Error)
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		rows, ok := v.([]any)
		if !ok {
			return fmt.Errorf("events: not a list: %T", v)
		}
		for _, x := range rows {
			m, _ := x.(map[string]any)
			name, _ := m["name"].(string)
			rec, _ := m["record"].(map[string]any)
			f := hostFact{handle: strings.TrimPrefix(name, InstanceFacts)}
			f.state, _ = rec["state"].(string)
			f.image, _ = rec["image"].(string)
			f.root, _ = rec["root"].(string)
			if f.handle == "" || f.handle == h.hostHandle {
				continue
			}
			out = append(out, f)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].handle < out[j].handle })
	return out, err
}

// exists: whether handle is an instance here (its record).
func (h *Host) exists(handle string) (bool, error) {
	_, ok, err := h.st.Record(store.InstanceKey(handle))
	return ok, err
}

// makeFrom: the instance f names made from its configured image, born with root = f.root.
func (h *Host) makeFrom(ctx context.Context, f hostFact) error {
	dir, ok := h.c.Images[f.image]
	if !ok {
		return fmt.Errorf("%w: %q names %q", ErrImage, f.handle, f.image)
	}
	im, err := boot.Folder(dir)
	if err != nil {
		return err
	}
	if f.root == "" {
		return fmt.Errorf("host: the fact of %q names no root", f.handle)
	}
	// A removed handle is kept stopped in memory (removeInstance); the making runs on the pool.
	h.setStopped(f.handle, false)
	if _, err := h.m.Make(ctx, f.handle, im, map[string][]string{"root": {f.root}}); err != nil {
		return fmt.Errorf("host: making %q from the image %q: %w", f.handle, f.image, err)
	}
	h.log.Info("host: an instance made", "handle", f.handle, "image", f.image, "root", f.root)
	return nil
}

// applyAtStart: f applied before the instances are recovered: the state records only (the recovery
// follows); made: f's instance was made here.
func (h *Host) applyAtStart(ctx context.Context, f hostFact) (made bool, err error) {
	have, err := h.exists(f.handle)
	if err != nil {
		return false, err
	}
	switch f.state {
	case StateRunning, StateStopped:
		if !have {
			if err := h.makeFrom(ctx, f); err != nil {
				return false, err
			}
			made = true
		}
		if err := h.recordStopped(f.handle, f.state == StateStopped); err != nil {
			return made, err
		}
		if made && f.state == StateStopped {
			delete(h.unrecovered, f.handle) // booted: it has had its start
		}
		return made, nil
	case StateRemoved:
		return false, h.removeInstance(ctx, f.handle)
	}
	return false, fmt.Errorf("host: the fact of %q gives the state %q", f.handle, f.state)
}

// recordStopped: the stopped record and the in-memory state set to on (the start's: no notice, no
// Recover; recoverAll and the follower's start read what it leaves).
func (h *Host) recordStopped(handle string, on bool) error {
	if h.Stopped(handle) == on {
		return nil
	}
	if on {
		if err := h.st.PutRecords(store.KV{Key: StoppedKey(handle), Value: stoppedValue}); err != nil {
			return err
		}
		h.setStopped(handle, true)
		h.unrecovered[handle] = true
		return nil
	}
	if err := h.st.DeleteRecords(StoppedKey(handle)); err != nil {
		return err
	}
	h.setStopped(handle, false)
	return nil
}

// apply: f applied to the running host.
func (h *Host) apply(ctx context.Context, f hostFact) error {
	have, err := h.exists(f.handle)
	if err != nil {
		return err
	}
	switch f.state {
	case StateRunning, StateStopped:
		if !have {
			if err := h.makeFrom(ctx, f); err != nil {
				return err
			}
			if h.fl != nil {
				h.fl.InstanceStarted(f.handle) // a handle made again: what the follower held of it read again
			}
		}
		if f.state == StateStopped {
			return h.StopInstance(ctx, f.handle)
		}
		return h.StartInstance(ctx, f.handle)
	case StateRemoved:
		return h.removeInstance(ctx, f.handle)
	}
	return fmt.Errorf("host: the fact of %q gives the state %q", f.handle, f.state)
}

// hostingNotices: the host's part of the pool's one sink: an emit of the host instance's fact, or its
// `failed`, wakes the loop. Never blocks, never calls the pool.
func (h *Host) hostingNotices(handle string, ns []pool.Notice) {
	if handle != h.hostHandle {
		return
	}
	for _, n := range ns {
		if n.Op == "failed" {
			wake(h.hostingWake)
			return
		}
		if n.Op != "emit" {
			continue
		}
		if e, err := pool.DecodeEmit(n.V); err == nil && strings.HasPrefix(e.Address, InstanceFacts) {
			wake(h.hostingWake)
			return
		}
	}
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// hostingLoop: on each wake, the facts read whole and applied; a pass that failed is tried again after
// the follower's back-off.
func (h *Host) hostingLoop(ctx context.Context) {
	defer h.hostingDone.Done()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.hostingWake:
		}
		if h.hostingPass(ctx) {
			failures = 0
			continue
		}
		if follow.Pause(ctx, failures) != nil {
			return
		}
		failures++
		wake(h.hostingWake)
	}
}

// hostingPass: one whole read, every fact applied; false when the read failed or an action failed for
// a reason that may pass (an image this host is not configured with, or the kernel's refusal of the
// boot, is logged and not tried again until a later fact or the next start).
func (h *Host) hostingPass(ctx context.Context) bool {
	facts, err := h.readFacts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			h.log.Warn("host: reading the host instance's facts; again later", "error", err)
		}
		return false
	}
	ok := true
	for _, f := range facts {
		if ctx.Err() != nil {
			return true
		}
		if err := h.apply(ctx, f); err != nil {
			h.log.Warn("host: a host instance fact not applied", "handle", f.handle, "state", f.state, "error", err)
			var fe *boot.FolderError
			var kr *kernel.Refusal
			if !errors.As(err, &fe) && !errors.As(err, &kr) && !errors.Is(err, ErrImage) {
				ok = false
			}
		}
	}
	return ok
}

// removeInstance: handle's set deleted (its memberships, pointers and keys) and its host records, on
// its queue, after every job queued before it; its handle free. Block bytes stay. Kept stopped in
// memory until it is made again (nothing runs on it, the front answers it as no instance, the follower
// does not ping it); NoticeStopped raised when it was running. A handle that is no instance here and
// has no set: nothing.
func (h *Host) removeInstance(ctx context.Context, handle string) error {
	if handle == h.hostHandle {
		return fmt.Errorf("%w: %q", ErrHostInstance, handle)
	}
	h.stateOp.Lock()
	defer h.stateOp.Unlock()
	have, err := h.exists(handle)
	if err != nil {
		return err
	}
	running := have && !h.Stopped(handle)
	h.setStopped(handle, true)
	err = h.p.Exclusive(ctx, handle, func() error {
		if err := h.st.DeleteRecords(store.InstanceKey(handle), StoppedKey(handle)); err != nil {
			return err
		}
		w, err := h.st.Writer(handle)
		if err != nil {
			return err
		}
		if _, ok, err := w.Pointer("log"); err != nil || !ok {
			return err
		}
		return h.st.DeleteSet(handle)
	})
	if err != nil {
		return fmt.Errorf("host: removing %s: %w", handle, err)
	}
	delete(h.unrecovered, handle)
	if running {
		h.sink(handle, []pool.Notice{{Op: NoticeStopped}})
	}
	if have {
		h.log.Info("host: an instance removed", "handle", handle)
	}
	return nil
}

// HostInstance: the host instance's handle.
func (h *Host) HostInstance() string { return h.hostHandle }
