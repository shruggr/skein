package deliver

import (
	"errors"
	"fmt"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

// deliver: one row offered until it is settled (Delivered or Refused) — host failures retried after
// the back-off — or a stop, or the end.
func (d *Deliverer) deliver(w *watcher, r row) (Result, error) {
	var res Result
	err := d.retry(w, "a delivery", func() (err error) {
		res, err = d.offer(w, r)
		return err
	})
	return res, err
}

// offer: the service arrival built from the row (wp/K4-build.md step 1), CHECK then COMMIT in ONE job
// on the watcher's commit queue; its answer classified (wp/H7-plan.md §5).
func (d *Deliverer) offer(w *watcher, r row) (Result, error) {
	callback, ok := r.record["callback"].(string)
	if !ok || chain.WatchAddress(w.handle, callback) != w.addr {
		return Result{}, stop{fmt.Sprintf("the event record's callback %v is not the watcher %s's", r.record["callback"], w.addr)}
	}
	list, ok := r.record["blocks"].([]any)
	if !ok {
		return Result{}, stop{"the event record names no blocks"}
	}
	t0 := time.Now()
	blocks, err := d.blocksOf(list)
	d.cost.blocks.Add(int64(time.Since(t0)))
	if err != nil {
		return Result{}, err
	}
	arrival := arrivalOf(r, callback, blocks, time.Now())
	var res Result
	t1 := time.Now()
	err = d.cfg.Pool.Job(d.ctx, w.handle, func(wr *pool.Writer) error {
		c, err := wr.Check(arrival)
		if err != nil {
			return err
		}
		if c.Error != "" {
			return stop{"check: " + c.Error}
		}
		fs, err := dagcbor.Fields(c.OK)
		if err != nil {
			return stop{"check: " + err.Error()}
		}
		if ref, ok := fs["refused"]; ok && len(fs) == 1 {
			res, err = d.refused(w, r, ref)
			return err
		}
		ready, ok := fs["ready"]
		if !ok || len(fs) != 1 {
			return stop{"check answered neither refused nor ready"}
		}
		cm, err := wr.Commit(ready)
		if cm.Appended.Defined() {
			// The entry is the commit; the marker moved with it (the pool drained it, or the next
			// writer will).
			if err != nil {
				d.log.Warn("deliver: committed; its processing is left to the next writer", "watcher", w.addr, "error", err)
			}
			res = Result{Outcome: Delivered}
			return nil
		}
		if err != nil {
			return err
		}
		if cm.Reply.Error != "" {
			return stop{"commit: " + cm.Reply.Error}
		}
		cf, err := dagcbor.Fields(cm.Reply.OK)
		if err != nil {
			return stop{"commit: " + err.Error()}
		}
		if _, ok := cf["committed"]; ok {
			res = Result{Outcome: Delivered}
			return nil
		}
		if ref, ok := cf["refused"]; ok {
			res, err = d.refused(w, r, ref)
			return err
		}
		return stop{"commit answered neither committed nor refused"}
	})
	d.cost.job.Add(int64(time.Since(t1)))
	d.cost.offers.Add(1)
	var refusal *kernel.Refusal
	if errors.As(err, &refusal) {
		return Result{}, stop{"the watcher's writer could not be opened: " + refusal.Text}
	}
	return res, err
}

// arrivalOf: the service event arrival (wp/K4-build.md "The arrival"): the record as the node's index
// holds it, its callback as the name, the node's place, the carried blocks, the host clock.
func arrivalOf(r row, callback string, blocks []any, now time.Time) map[string]any {
	return map[string]any{
		"event":   r.record,
		"name":    callback,
		"time":    stamp(now),
		"service": "chain",
		"place":   placeValue(r.place),
		"blocks":  blocks,
	}
}

// refused: what a refusal of the watcher's kernel means (Q2): ERR_DELIVERED → Delivered (the marker
// is at or past it); ERR_HALTED → stop; anything else → Refused, final (nothing written there).
func (d *Deliverer) refused(w *watcher, r row, raw dagcbor.Raw) (Result, error) {
	m, err := dagcbor.Map(raw)
	if err != nil {
		return Result{}, stop{"a refusal: " + err.Error()}
	}
	status, _ := m["status"].(int64)
	code, _ := m["code"].(string)
	reason, _ := m["reason"].(string)
	switch code {
	case "ERR_DELIVERED":
		return Result{Outcome: Delivered}, nil
	case "ERR_HALTED":
		return Result{}, stop{fmt.Sprintf("the instance is halted (503 ERR_HALTED): %s", reason)}
	}
	res := Result{Outcome: Refused, Status: status, Code: code, Reason: reason, Place: r.place}
	if status == 404 || code == "ERR_SERVICE" {
		d.log.Error("deliver: an event refused by the watcher's wiring", "watcher", w.addr, "s", r.place.S, "i", r.place.I, "status", status, "code", code, "reason", reason)
	} else {
		d.log.Warn("deliver: an event refused by the watcher", "watcher", w.addr, "s", r.place.S, "i", r.place.I, "status", status, "code", code, "reason", reason)
	}
	return res, nil
}

// blocksOf: [{cid, bytes}] for the record's block CIDs, from the node's set (a store view: the node,
// then the header holder). A block it does not hold is a store failure (retried).
func (d *Deliverer) blocksOf(list []any) ([]any, error) {
	v, err := d.cfg.Store.View(d.cfg.Node)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	out := make([]any, 0, len(list))
	for _, x := range list {
		c, ok := x.(cid.Cid)
		if !ok {
			return nil, stop{fmt.Sprintf("the event record's blocks hold %T, not a CID", x)}
		}
		b, ok, err := v.Get(c.Bytes())
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("deliver: block %s is not in the node's set", c)
		}
		out = append(out, map[string]any{"cid": c, "bytes": b})
	}
	return out, nil
}
