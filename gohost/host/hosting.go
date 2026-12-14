package host

// THE HOST INSTANCE (design section 8). A home's first start boots it as the genesis (from the image
// embedded in the binary, gohost/hostimage, or Config.HostImage): its image carries the claim row, so
// it is born unclaimed and whoever claims it is root. Create, stop, start and remove are signed
// requests to it; its host app states ONE fact per handle, `host/instance/<handle>` {handle, state:
// running | stopped | removed, image, root, at}; list and "which instances is this key root
// of" are its reads. The host follows those facts and makes the hosting match them:
//
//   running   the instance made when it is not (from the configured image the fact names, Config.Images,
//             born with root = the fact's root: the key that signed the create), run (stopped.go)
//   stopped   made when it is not; not run
//   removed   not run; its set deleted (memberships, keys); the handle free. Block bytes
//             stay (no collector).
//
// The facts are the list: the host keeps no record of its own (which instances run is in memory,
// stopped.go). Every action is a function of the latest fact and whether the handle is made (its
// set's first step: the boot's one write, store.Made), so it is done at most once and again only when undone:
// the start reads the facts WHOLE (after the host instance runs, before any other instance does) and
// applies them; after the start, the hosting is a live service of the host's tool (gohost/tell, plan
// 5.4): told a save of the host instance's `host/instance/<handle>` fact, a loop applies that handle's
// latest fact. A fact whose action a crash cut off is finished by the next start. The host instance itself always runs: a home without it has it booted
// (from its image), one with it has it recovered; it is never stopped or removed (its app refuses the
// requests; the in-process calls refuse it too).

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/hostimage"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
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

// startHosting: the start's part (before every other instance runs): the host instance booted when it
// is not made, else run; its facts read whole and applied; the instances they say run run through
// Kernels workers (any failure: the host does not start).
func (h *Host) startHosting(ctx context.Context) error {
	hi := h.hostHandle
	made, err := h.m.Made(hi)
	if err != nil {
		return fmt.Errorf("host: the host instance %q: %w", hi, err)
	}
	if !made {
		im, err := h.hostImage()
		if err != nil {
			return fmt.Errorf("host: the host instance's image: %w", err)
		}
		if _, err := h.m.Make(ctx, hi, im, nil); err != nil {
			return fmt.Errorf("host: booting the host instance %q: %w", hi, err)
		}
		h.log.Info("host: the host instance booted", "handle", hi)
	} else if err := h.run(ctx, hi); err != nil {
		return fmt.Errorf("host: not started: the host instance: %w", err)
	}
	facts, err := h.readFacts(ctx)
	if err != nil {
		return fmt.Errorf("host: reading the host instance's facts: %w", err)
	}
	var recover []string
	for _, f := range facts {
		again, err := h.applyAtStart(ctx, f)
		if err != nil {
			h.log.Warn("host: a host instance fact not applied", "handle", f.handle, "state", f.state, "error", err)
		}
		if again {
			recover = append(recover, f.handle)
		}
	}
	return h.recoverAll(ctx, recover)
}

// readFacts: the host instance's latest fact of every handle, in handle order (the start's whole
// read).
func (h *Host) readFacts(ctx context.Context) ([]hostFact, error) {
	var out []hostFact
	err := h.p.View(ctx, h.hostHandle, func(v store.View) error {
		fs, err := store.LatestUnder(v, InstanceFacts)
		if err != nil {
			return err
		}
		out, err = hostFacts(v, h.hostHandle, fs)
		return err
	})
	return out, err
}

// readFact: the host instance's latest fact of handle; false: none.
func (h *Host) readFact(ctx context.Context, handle string) (hostFact, bool, error) {
	var out []hostFact
	err := h.p.View(ctx, h.hostHandle, func(v store.View) error {
		f, ok, err := store.Latest(v, InstanceFacts+handle)
		if err != nil || !ok {
			return err
		}
		out, err = hostFacts(v, h.hostHandle, []store.FactAt{f})
		return err
	})
	if err != nil || len(out) == 0 {
		return hostFact{}, false, err
	}
	return out[0], true, nil
}

// hostFacts: the host instance's facts fs, their records read from v, as facts (the host instance's
// own handle and an empty one left out), in handle order.
func hostFacts(v store.View, hostHandle string, fs []store.FactAt) ([]hostFact, error) {
	var out []hostFact
	for _, fa := range fs {
		b, ok, err := v.Get(fa.Record.Bytes())
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("the record %s of %s is not in the store", fa.Record, fa.Name)
		}
		rec, err := dagcbor.Map(b)
		if err != nil {
			return nil, fmt.Errorf("the record of %s: %w", fa.Name, err)
		}
		f := hostFact{handle: strings.TrimPrefix(fa.Name, InstanceFacts)}
		f.state, _ = rec["state"].(string)
		f.image, _ = rec["image"].(string)
		f.root, _ = rec["root"].(string)
		if f.handle == "" || f.handle == hostHandle {
			continue
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].handle < out[j].handle })
	return out, nil
}

// makeFrom: the instance f names made from its configured image, born with root = f.root and
// chain.status = the `chain` instance's identity key.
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
	// The `chain` instance's key holds chain.status here (X12): its signed rejection statements, one
	// for every follower, pass the chain app's row /chain/rejected/.
	ck, err := h.ks.Identity(ChainInstance)
	if err != nil {
		return fmt.Errorf("host: the chain instance's identity key: %w", err)
	}
	if _, err := h.m.Make(ctx, f.handle, im, map[string][]string{"root": {f.root}, RejectRole: {hex.EncodeToString(ck)}}); err != nil {
		return fmt.Errorf("host: making %q from the image %q: %w", f.handle, f.image, err)
	}
	h.log.Info("host: an instance made", "handle", f.handle, "image", f.image, "root", f.root)
	return nil
}

// applyAtStart: f applied before any instance but the host instance runs: made when it is not (a made
// instance runs: not again when stopped); removed; recover: f says run a made instance that has not
// had its start (recoverAll runs it).
func (h *Host) applyAtStart(ctx context.Context, f hostFact) (recover bool, err error) {
	switch f.state {
	case StateRunning, StateStopped:
		made, err := h.m.Made(f.handle)
		if err != nil {
			return false, err
		}
		if !made {
			if err := h.makeFrom(ctx, f); err != nil {
				return false, err
			}
			if f.state == StateStopped {
				h.setRunning(f.handle, false, nil) // booted: it has had its start
			}
			return false, nil
		}
		return f.state == StateRunning, nil
	case StateRemoved:
		return false, h.removeInstance(ctx, f.handle)
	}
	return false, fmt.Errorf("host: the fact of %q gives the state %q", f.handle, f.state)
}

// apply: f applied to the running host.
func (h *Host) apply(ctx context.Context, f hostFact) error {
	switch f.state {
	case StateRunning, StateStopped:
		made, err := h.m.Made(f.handle)
		if err != nil {
			return err
		}
		if !made {
			if err := h.makeFrom(ctx, f); err != nil { // it runs (Booted)
				return err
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

// hostingService: the hosting as a live service of the tool: the host instance's `host/instance/`
// facts; each told handle queued for the loop (hostingLoop), which applies its latest fact.
func (h *Host) hostingService() tell.Service {
	return tell.Service{Name: "hosting", Patterns: []tell.Pattern{{Source: h.hostHandle, Prefix: InstanceFacts}},
		Handle: func(w *tell.Work) {
			h.hostingMu.Lock()
			for _, f := range w.Facts {
				if hd := strings.TrimPrefix(f.Name, InstanceFacts); hd != "" && hd != h.hostHandle {
					h.hostingTold[hd] = true
				}
			}
			h.hostingMu.Unlock()
			wake(h.hostingWake)
			w.Done()
		}}
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// hostingLoop: on each wake, every handle told applied (its latest fact); a pass that failed is tried
// again after a back-off (tell.Pause).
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
		if tell.Pause(ctx, failures) != nil {
			return
		}
		failures++
		wake(h.hostingWake)
	}
}

// hostingPass: every handle told, its latest fact read and applied; false when a read failed or an
// action failed for a reason that may pass (the handle is kept for the next pass; an image this host
// is not configured with, or the kernel's refusal of the boot, is logged and not tried again until a
// later fact or the next start).
func (h *Host) hostingPass(ctx context.Context) bool {
	h.hostingMu.Lock()
	told := h.hostingTold
	h.hostingTold = map[string]bool{}
	h.hostingMu.Unlock()
	handles := make([]string, 0, len(told))
	for hd := range told {
		handles = append(handles, hd)
	}
	sort.Strings(handles)
	ok := true
	again := func(hd string) {
		h.hostingMu.Lock()
		h.hostingTold[hd] = true
		h.hostingMu.Unlock()
		ok = false
	}
	for i, hd := range handles {
		if ctx.Err() != nil {
			for _, rest := range handles[i:] {
				again(rest)
			}
			return true
		}
		f, found, err := h.readFact(ctx, hd)
		if err != nil {
			if ctx.Err() == nil {
				h.log.Warn("host: reading a host instance fact; again later", "handle", hd, "error", err)
			}
			again(hd)
			continue
		}
		if !found {
			continue
		}
		if err := h.apply(ctx, f); err != nil {
			h.log.Warn("host: a host instance fact not applied", "handle", f.handle, "state", f.state, "error", err)
			var fe *boot.FolderError
			var kr *kernel.Refusal
			if !errors.As(err, &fe) && !errors.As(err, &kr) && !errors.Is(err, ErrImage) {
				again(hd)
			}
		}
	}
	return ok
}

// removeInstance: handle not run, its set deleted (its memberships and keys) on its queue,
// after every job queued before it; its handle free. Block bytes stay. The services told it stopped
// when it was running, and what they kept for it dropped (tell.Tool.Removed). A handle that is no
// instance here: nothing.
func (h *Host) removeInstance(ctx context.Context, handle string) error {
	if handle == h.hostHandle {
		return fmt.Errorf("%w: %q", ErrHostInstance, handle)
	}
	h.stateOp.Lock()
	defer h.stateOp.Unlock()
	running := !h.Stopped(handle)
	h.setRunning(handle, false, nil)
	have := false
	err := h.p.Exclusive(ctx, handle, func() error {
		made, err := h.m.Made(handle)
		if err != nil || !made {
			return err
		}
		have = true
		return h.st.DeleteSet(handle)
	})
	if err != nil {
		return fmt.Errorf("host: removing %s: %w", handle, err)
	}
	if running {
		h.tool.Stopped(handle)
	}
	if err := h.tool.Removed(handle); err != nil {
		h.log.Warn("host: what the services kept for a removed instance not dropped (dropped when next skipped or at the next start)", "handle", handle, "error", err)
	}
	if have {
		h.log.Info("host: an instance removed", "handle", handle)
	}
	return nil
}

// HostInstance: the host instance's handle.
func (h *Host) HostInstance() string { return h.hostHandle }
