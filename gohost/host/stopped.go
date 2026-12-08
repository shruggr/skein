package host

// RUNNING and STOPPED instances (BUILD-host H5; the owner, 2026-12-04: "A disabled token means we are no
// longer running that overlay topic. Not that we delete it, but it does not serve or wake or anything").
// The host knows IN MEMORY which instances it runs; nothing of it is stored (plan-host-cleanups.md stage
// 2: the host instance's facts are the list). The host instance always runs. Every other instance runs
// once the host program starts it: the stock host from its host instance's facts (hosting.go: at the
// start, before anything else runs, then on each wake); a product's program by its own logic, with
// Make (a made instance runs), StartInstance and StopInstance. After a restart nothing runs but what the
// host program starts again (no scan of the store).
//
// While not running (stopped, or never started in this process): the pool runs nothing on it
// (pool.Config.Stopped: no step, check or view; calls already running finish); the front answers it as
// a handle that is no instance here; the follower does not ping it (follow.Config.Stopped). Every
// notice consumer is told of a stop and a start through the one sink with a host notice (Op
// NoticeStopped / NoticeStarted, V nil), so a follower outside the host acts on it. Nothing is deleted.
//
// A start runs the instance's Recover when this process has not booted or recovered it, reads its apps
// from its genesis (the heads `<app>/app`, one per installed app), reads its subscriptions again and
// pings each whose fact exists (follow.Follower.InstanceStarted), and sends NoticeStarted.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/follow"
	"github.com/shruggr/skein/gohost/pool"
)

// The host notices a stop and a start raise through Config.Notices (V nil), after the change.
const (
	NoticeStopped = "stopped"
	NoticeStarted = "started"
)

// Stopped: whether the host does not run the instance handle now — stopped, or not started in this
// process, or no instance at all. Cheap; safe from any goroutine.
func (h *Host) Stopped(handle string) bool {
	h.runMu.RLock()
	defer h.runMu.RUnlock()
	_, ok := h.running[handle]
	return !ok
}

// Instances: the instances the host runs now, each with its apps, in handle order.
func (h *Host) Instances() []follow.Instance {
	h.runMu.RLock()
	defer h.runMu.RUnlock()
	out := make([]follow.Instance, 0, len(h.running))
	for hd, apps := range h.running {
		out = append(out, follow.Instance{Handle: hd, Apps: apps})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Handle < out[j].Handle })
	return out
}

// setRunning: handle run with apps (on), or not run (off).
func (h *Host) setRunning(handle string, on bool, apps []string) {
	h.runMu.Lock()
	defer h.runMu.Unlock()
	if on {
		h.running[handle] = apps
	} else {
		delete(h.running, handle)
	}
}

// booted: the Maker made in (boot.Config.Booted): it runs now, with the apps of its boot, and has had
// its start in this process; the follower reads its subscriptions.
func (h *Host) booted(in boot.Instance) {
	h.runMu.Lock()
	h.running[in.Handle] = in.Apps
	h.started[in.Handle] = true
	h.runMu.Unlock()
	if h.fl != nil {
		h.fl.InstanceStarted(in.Handle)
	}
}

// run: handle running: its Recover when this process has not had its start, its apps read from its
// genesis. A failure leaves it not running.
func (h *Host) run(ctx context.Context, handle string) error {
	h.runMu.Lock()
	started := h.started[handle]
	h.runMu.Unlock()
	h.setRunning(handle, true, nil) // the pool runs nothing on a handle not running
	if !started {
		if err := h.p.Recover(ctx, handle); err != nil {
			h.setRunning(handle, false, nil)
			return fmt.Errorf("recovering %s: %w", handle, err)
		}
		h.runMu.Lock()
		h.started[handle] = true
		h.runMu.Unlock()
	}
	apps, err := h.appsOf(ctx, handle)
	if err != nil {
		h.setRunning(handle, false, nil)
		return fmt.Errorf("reading the apps of %s: %w", handle, err)
	}
	h.setRunning(handle, true, apps)
	return nil
}

// appsOf: the apps installed in handle, from its genesis's heads (`<app>/app`, one per installed app:
// the same set the boot answered), sorted. A genesis with no heads installed none (the boot writes no
// `heads` then: kernel-zig/src/boot_rules.zig; the chain instance's image has no apps).
func (h *Host) appsOf(ctx context.Context, handle string) ([]string, error) {
	var apps []string
	err := h.p.View(ctx, handle, func(c *pool.Call) error {
		r, err := c.Op("genesis", nil)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("genesis: %s", r.Error)
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		g, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("genesis: not a map")
		}
		heads, _ := g["heads"].(map[string]any)
		for k := range heads {
			if app, ok := strings.CutSuffix(k, "/app"); ok {
				apps = append(apps, app)
			}
		}
		return nil
	})
	sort.Strings(apps)
	return apps, err
}

// stateCheck: handle is an instance here (made: boot.Maker.Made).
func (h *Host) stateCheck(handle string) error {
	if made, err := h.m.Made(handle); err != nil {
		return err
	} else if !made {
		return fmt.Errorf("%w: %q", boot.ErrNoInstance, handle)
	}
	return nil
}

// StopInstance: handle not run (see the file comment); stopping one not running changes nothing. An
// unknown handle: boot.ErrNoInstance; the host instance: ErrHostInstance.
func (h *Host) StopInstance(ctx context.Context, handle string) error {
	if handle == h.hostHandle {
		return fmt.Errorf("%w: %q", ErrHostInstance, handle)
	}
	h.stateOp.Lock()
	defer h.stateOp.Unlock()
	if err := h.stateCheck(handle); err != nil {
		return err
	}
	if h.Stopped(handle) {
		return nil
	}
	h.setRunning(handle, false, nil)
	h.sink(handle, []pool.Notice{{Op: NoticeStopped}})
	h.log.Info("host: an instance stopped", "handle", handle)
	return nil
}

// StartInstance: handle run (see the file comment); starting a running one changes nothing. An unknown
// handle: boot.ErrNoInstance. A Recover that fails leaves it stopped.
func (h *Host) StartInstance(ctx context.Context, handle string) error {
	h.stateOp.Lock()
	defer h.stateOp.Unlock()
	if err := h.stateCheck(handle); err != nil {
		return err
	}
	if !h.Stopped(handle) {
		return nil
	}
	if err := h.run(ctx, handle); err != nil {
		return fmt.Errorf("host: %w (it stays stopped)", err)
	}
	if h.fl != nil {
		h.fl.InstanceStarted(handle)
	}
	h.sink(handle, []pool.Notice{{Op: NoticeStarted}})
	h.log.Info("host: an instance started", "handle", handle)
	return nil
}
