package host

// A STOPPED instance (BUILD-host H5; the owner, 2026-12-04: "A disabled token means we are no longer
// running that overlay topic. Not that we delete it, but it does not serve or wake or anything"). An
// instance is running or stopped. The state is the HOST's record beside the instance record —
// StoppedKey(handle), present while stopped — never a fact in the instance (a stopped instance is never
// woken, so it cannot be asked to start itself). It survives a restart.
//
// While stopped: the pool runs nothing on it (pool.Config.Stopped: no step, check or view; calls already
// running finish); the front answers it as a handle that is no instance here; the node's events
// addressed to it are held, not delivered and not dropped (deliver.Config.Stopped); the watch registrar
// skips it (chain.WatchesConfig.Stopped); its start's Recover is not run. Every notice consumer is told
// through the one sink with a host notice (Op NoticeStopped / NoticeStarted, V nil), so a follower
// outside the host (the peers service: it leaves the instance's topics) acts on it. The node itself is
// never stopped. Nothing is deleted.
//
// Start puts everything back: the record removed, the instance's Recover run when this process has not
// run it, its held events delivered from its own marker in the node's order, its watch facts read again,
// NoticeStarted sent.

import (
	"context"
	"fmt"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// The host notices a stop and a start raise through Config.Notices (V nil), after the change.
const (
	NoticeStopped = "stopped"
	NoticeStarted = "started"
)

// stoppedTag: the host record of a stopped instance, 's' ‖ handle (dag-cbor {}).
const stoppedTag = 's'

// StoppedKey: the host record that marks handle stopped.
func StoppedKey(handle string) []byte { return append([]byte{stoppedTag}, handle...) }

// loadStopped: the stopped handles from their records (the start, before the pool is made).
func (h *Host) loadStopped() error {
	h.stopped = map[string]bool{}
	h.unrecovered = map[string]bool{}
	return h.st.ScanRecords([]byte{stoppedTag}, func(k, _ []byte) error {
		h.stopped[string(k[1:])] = true
		return nil
	})
}

// Stopped: whether the host has stopped the instance handle. Cheap; safe from any goroutine.
func (h *Host) Stopped(handle string) bool {
	h.stopMu.RLock()
	defer h.stopMu.RUnlock()
	return h.stopped[handle]
}

func (h *Host) setStopped(handle string, on bool) {
	h.stopMu.Lock()
	defer h.stopMu.Unlock()
	if on {
		h.stopped[handle] = true
	} else {
		delete(h.stopped, handle)
	}
}

// stateCheck: handle is an instance here and not the node.
func (h *Host) stateCheck(handle string) error {
	if handle == h.c.Node {
		return fmt.Errorf("%w: %q", boot.ErrNodeState, handle)
	}
	if _, ok, err := h.st.Record(store.InstanceKey(handle)); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%w: %q", boot.ErrNoInstance, handle)
	}
	return nil
}

// StopInstance: handle stopped (see the file comment); stopping a stopped one changes nothing. An
// unknown handle: boot.ErrNoInstance; the node: boot.ErrNodeState.
func (h *Host) StopInstance(ctx context.Context, handle string) error {
	h.stateOp.Lock()
	defer h.stateOp.Unlock()
	if err := h.stateCheck(handle); err != nil {
		return err
	}
	if h.Stopped(handle) {
		return nil
	}
	if err := h.st.PutRecords(store.KV{Key: StoppedKey(handle), Value: dagcbor.MustEncode(map[string]any{})}); err != nil {
		return fmt.Errorf("host: recording %s stopped: %w", handle, err)
	}
	h.setStopped(handle, true)
	h.sink(handle, []pool.Notice{{Op: NoticeStopped}})
	h.log.Info("host: an instance stopped", "handle", handle)
	return nil
}

// StartInstance: handle running again (see the file comment); starting a running one changes
// nothing. An unknown handle: boot.ErrNoInstance; the node: boot.ErrNodeState. A Recover that fails
// leaves it stopped.
func (h *Host) StartInstance(ctx context.Context, handle string) error {
	h.stateOp.Lock()
	defer h.stateOp.Unlock()
	if err := h.stateCheck(handle); err != nil {
		return err
	}
	if !h.Stopped(handle) {
		return nil
	}
	h.setStopped(handle, false)
	if h.unrecovered[handle] {
		if err := h.p.Recover(ctx, handle); err != nil {
			h.setStopped(handle, true)
			return fmt.Errorf("host: recovering %s: %w (it stays stopped)", handle, err)
		}
		delete(h.unrecovered, handle)
	}
	if err := h.st.DeleteRecords(StoppedKey(handle)); err != nil {
		h.setStopped(handle, true)
		return fmt.Errorf("host: recording %s started: %w (it stays stopped)", handle, err)
	}
	if h.dl != nil {
		if err := h.dl.Started(ctx, handle); err != nil {
			h.log.Warn("host: the started instance's callbacks not read; the next pass wakes them", "handle", handle, "error", err)
		}
	}
	if h.wt != nil {
		h.wt.ReadWhole(handle)
	}
	if h.sb != nil {
		h.sb.ReadWhole(handle)
	}
	h.sink(handle, []pool.Notice{{Op: NoticeStarted}})
	h.log.Info("host: an instance started", "handle", handle)
	return nil
}
