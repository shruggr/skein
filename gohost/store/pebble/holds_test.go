package pebble_test

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"

	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/store/storetest"
)

// The store's holds (plan-chain-instance.md sections 7-10; the owner's 7.1): a check reads the
// database as it is (no lock before a snapshot); a commit compares what it relied on and writes as one
// step; a hold covers only the facts a write touches (exclusive) or relied on (shared). Each test holds
// one write's WAL sync (Pebble's errorfs wrapper, as TestSyncWhenAKeyChanges): Pebble has applied and
// published that write by then, and every later synced commit's Sync waits on the same WAL, so "does
// not wait" shows as "its write is applied and visible", never as "its Sync returned".

// fk: the key of version ver of fact name (store.FactKey's layout: v ‖ name ‖ 0 ‖ ver).
func fk(name, ver string) []byte { return []byte("v" + name + "\x00" + ver) }

// heldWAL: an engine whose WAL syncs are held while holding is set, until release.
type heldWAL struct {
	e        *pebble.Engine
	holding  atomic.Bool
	entered  chan struct{}
	hold     chan struct{}
	once     sync.Once
	pollers  sync.WaitGroup
	stopPoll atomic.Bool
}

func newHeldWAL(t *testing.T) *heldWAL {
	t.Helper()
	h := &heldWAL{entered: make(chan struct{}, 64), hold: make(chan struct{})}
	fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op) error {
		if isWALSync(op) && h.holding.Load() {
			h.entered <- struct{}{}
			<-h.hold
		}
		return nil
	}))
	e, err := pebble.Open("db", pebble.Options{FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	h.e = e
	t.Cleanup(func() { // released first, pollers ended, then closed: a failed test never hangs
		h.release()
		h.stopPoll.Store(true)
		h.pollers.Wait()
		e.Close()
	})
	return h
}

func (h *heldWAL) release() { h.once.Do(func() { h.holding.Store(false); close(h.hold) }) }

// held: f (a commit) run with the WAL sync held; returns once its sync is entered, with f's answer
// to come.
func (h *heldWAL) held(t *testing.T, f func() error) <-chan error {
	t.Helper()
	h.holding.Store(true)
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case <-h.entered:
	case err := <-done:
		t.Fatalf("the held write returned before its sync: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the held write never reached its sync")
	}
	return done
}

// within: whether cond (which may block) holds within d, polled.
func (h *heldWAL) within(d time.Duration, cond func() bool) bool {
	yes := make(chan struct{})
	h.pollers.Add(1)
	go func() {
		defer h.pollers.Done()
		for !h.stopPoll.Load() {
			if cond() {
				close(yes)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	select {
	case <-yes:
		return true
	case <-time.After(d):
		return false
	}
}

// at: the stream's tip as a fresh view of set reads it now.
func (h *heldWAL) at(set string) []byte {
	v, _ := h.e.View(set)
	defer v.Close()
	p, _ := storetest.At(v)
	return p
}

// chainKey: a chain key as a fresh chain view reads it now.
func (h *heldWAL) chainKey(k []byte) []byte {
	v, _ := h.e.ChainView()
	defer v.Close()
	x, _, _ := v.Key(k)
	return x
}

// factRead: every version of fact name of source, as a check reads it by name and the host notes it.
func factRead(t *testing.T, e store.Engine, source, name string) store.Range {
	t.Helper()
	v, err := store.Source(e, source)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	lo, hi := []byte("v"+name+"\x00"), []byte("v"+name+"\x01")
	rows, err := v.Keys(lo, hi, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	return store.Range{Source: source, Lo: lo, Hi: hi, Got: store.Found(rows)}
}

// commitSet: a batch of set moving its tip (from the tip it holds now) to a block of body, putting
// keys kv (k, v, k, v…), holding rs. → the block's CID and the commit's answer.
func commitSet(e store.Engine, set string, body string, kv [][]byte, rs ...store.Range) ([]byte, error) {
	w, err := e.Writer(set)
	if err != nil {
		return nil, err
	}
	from, err := storetest.ReadTip(w, storetest.StreamTip)
	if err != nil {
		return nil, err
	}
	b := []byte(body)
	c := storetest.RawCID(b)
	w.Begin()
	w.Put(c, b)
	for i := 0; i+1 < len(kv); i += 2 {
		w.PutKey(kv[i], kv[i+1])
	}
	storetest.MoveTip(w, storetest.StreamTip, c, from)
	w.(store.Conditional).Hold(rs...)
	return c, w.Commit()
}

const soon = 2 * time.Second

// 7.1 point 4, "We read the database, not the disk": while a write's sync is held, a fresh view's and
// a fresh chain view's first reads return at once with the database as it is (the held write
// included); a view whose snapshot came before keeps what it read.
func TestViewsReadTheDatabaseNow(t *testing.T) {
	h := newHeldWAL(t)
	c1, err := commitSet(h.e, "a", "tip one", nil)
	if err != nil {
		t.Fatal(err)
	}
	k := fk("chain/x", "1")
	if err := h.e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: k, Value: []byte("one")}}}); err != nil {
		t.Fatal(err)
	}
	before, _ := h.e.View("a")
	defer before.Close()
	beforeChain, _ := h.e.ChainView()
	defer beforeChain.Close()
	if p, _ := storetest.At(before); !bytes.Equal(p, c1) {
		t.Fatalf("before: %x", p)
	}
	if x, _, _ := beforeChain.Key(k); !bytes.Equal(x, []byte("one")) {
		t.Fatalf("chain before: %q", x)
	}
	c2 := storetest.RawCID([]byte("tip two"))
	done := h.held(t, func() error {
		w, _ := h.e.Writer("a")
		from, _ := storetest.ReadTip(w, storetest.StreamTip)
		w.Begin()
		w.Put(c2, []byte("tip two"))
		storetest.MoveTip(w, storetest.StreamTip, c2, from)
		w.(store.Conditional).Chain(store.ChainPart{Conds: []store.Cond{{Key: k, Want: []byte("one")}},
			Puts: []store.KV{{Key: k, Value: []byte("two")}}})
		return w.Commit()
	})
	if !h.within(soon, func() bool { return bytes.Equal(h.at("a"), c2) }) {
		t.Fatal("a fresh view's first read did not answer the database as it is while a write's sync was held")
	}
	if !h.within(soon, func() bool { return bytes.Equal(h.chainKey(k), []byte("two")) }) {
		t.Fatal("a fresh chain view's first read did not answer the database as it is while a write's sync was held")
	}
	if p, _ := storetest.At(before); !bytes.Equal(p, c1) {
		t.Fatalf("a view whose snapshot came before reads %x, want %x", p, c1)
	}
	if x, _, _ := beforeChain.Key(k); !bytes.Equal(x, []byte("one")) {
		t.Fatalf("a chain view whose snapshot came before reads %q", x)
	}
	h.release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// 7.1 point 3, "localized to specific facts is fine. The whole engine is not": while a write of fact A
// is held in its sync, a commit that relied on another fact B is applied meanwhile — B of the same
// instance, B of the chain, and a chain fact H that both only relied on.
func TestHoldsAreFactsOnly(t *testing.T) {
	t.Run("another instance's fact", func(t *testing.T) {
		h := newHeldWAL(t)
		_, err := commitSet(h.e, "x", "x one", [][]byte{fk("x/a", "1"), []byte("a1"), fk("x/b", "1"), []byte("b1")})
		if err != nil {
			t.Fatal(err)
		}
		rb := factRead(t, h.e, "x", "x/b")
		done := h.held(t, func() error {
			_, err := commitSet(h.e, "x", "x two", [][]byte{fk("x/a", "2"), []byte("a2")})
			return err
		})
		yc := storetest.RawCID([]byte("y one"))
		ydone := make(chan error, 1)
		go func() { _, err := commitSet(h.e, "y", "y one", nil, rb); ydone <- err }()
		if !h.within(soon, func() bool { return bytes.Equal(h.at("y"), yc) }) {
			t.Fatal("a commit relying on x's fact B was not applied while x's write of fact A was held")
		}
		h.release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := <-ydone; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a chain fact", func(t *testing.T) {
		h := newHeldWAL(t)
		if err := h.e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: fk("chain/b", "1"), Value: []byte("b1")}}}); err != nil {
			t.Fatal(err)
		}
		rb := factRead(t, h.e, store.ChainSource, "chain/b")
		done := h.held(t, func() error {
			return h.e.ChainCommit(store.ChainPart{Conds: []store.Cond{{Key: fk("chain/a", "1"), Absent: true}},
				Puts: []store.KV{{Key: fk("chain/a", "1"), Value: []byte("a1")}}})
		})
		zc := storetest.RawCID([]byte("z one"))
		zdone := make(chan error, 1)
		go func() { _, err := commitSet(h.e, "z", "z one", nil, rb); zdone <- err }()
		if !h.within(soon, func() bool { return bytes.Equal(h.at("z"), zc) }) {
			t.Fatal("a commit relying on chain fact B was not applied while a chain write of fact A was held")
		}
		h.release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := <-zdone; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("two parts relying on one header fact", func(t *testing.T) {
		h := newHeldWAL(t)
		hk := fk("chain/header/0000000002", "1")
		if err := h.e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: hk, Value: []byte("h")}}}); err != nil {
			t.Fatal(err)
		}
		relies := []store.Cond{{Key: hk, Want: []byte("h")}, {Key: fk("chain/header/0000000002", "2"), Absent: true}}
		part := func(tx string) store.ChainPart {
			k := fk("chain/tx/"+tx, "1")
			return store.ChainPart{Conds: append(append([]store.Cond(nil), relies...), store.Cond{Key: k, Absent: true}),
				Puts: []store.KV{{Key: k, Value: []byte("mined")}}}
		}
		done := h.held(t, func() error { return h.e.ChainCommit(part("t1")) })
		second := make(chan error, 1)
		go func() { second <- h.e.ChainCommit(part("t2")) }()
		if !h.within(soon, func() bool { return bytes.Equal(h.chainKey(fk("chain/tx/t2", "1")), []byte("mined")) }) {
			t.Fatal("a part relying on header fact H was not applied while another part relying on H was held")
		}
		h.release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := <-second; err != nil {
			t.Fatal(err)
		}
	})
}

// 7.1 point 1, "we are not taking actions on a changed fact between read and write": the compare and
// the write are one step.
func TestCompareAndWriteIsOneStep(t *testing.T) {
	t.Run("an own read of a set named chain is compared with its own keys", func(t *testing.T) {
		h := newHeldWAL(t)
		set := store.ChainSource // an instance whose handle is `chain`
		_, err := commitSet(h.e, set, "own one", [][]byte{fk("x", "1"), []byte("own")})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: fk("x", "1"), Value: []byte("chain's")}}}); err != nil {
			t.Fatal(err)
		}
		// Its own read of fact y (absent), as the host files it: the instance's own.
		k := fk("y", "1")
		r := store.KeyRange("", k, false)
		r.Own = true
		_, err = commitSet(h.e, set, "own two", [][]byte{k, []byte("now here")}) // another commit of the set writes it
		if err != nil {
			t.Fatal(err)
		}
		var ref *store.Refused
		if _, err := commitSet(h.e, set, "own three", nil, r); !errors.As(err, &ref) || !ref.Own {
			t.Fatalf("a changed own key: %v, want refused (Refused.Own)", err)
		}
		// Unchanged own keys, the chain area's same key changed: written.
		v, _ := h.e.View(set)
		_, ok, _ := v.Key(fk("x", "1"))
		v.Close()
		r2 := store.KeyRange("", fk("x", "1"), ok)
		r2.Own = true
		if err := h.e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: fk("x", "2"), Value: []byte("chain's next")}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := commitSet(h.e, set, "own four", nil, r2); err != nil {
			t.Fatalf("own keys unchanged, the chain area moved: %v", err)
		}
	})
	t.Run("a reliance on a fact being written waits for that write, then is refused", func(t *testing.T) {
		h := newHeldWAL(t)
		_, err := commitSet(h.e, "x", "x one", [][]byte{fk("x/a", "1"), []byte("a1")})
		if err != nil {
			t.Fatal(err)
		}
		ra := factRead(t, h.e, "x", "x/a")
		done := h.held(t, func() error {
			_, err := commitSet(h.e, "x", "x two", [][]byte{fk("x/a", "2"), []byte("a2")})
			return err
		})
		yc := storetest.RawCID([]byte("y one"))
		ydone := make(chan error, 1)
		go func() { _, err := commitSet(h.e, "y", "y one", nil, ra); ydone <- err }()
		if h.within(300*time.Millisecond, func() bool { return bytes.Equal(h.at("y"), yc) }) {
			t.Fatal("a commit relying on x's fact A was applied while x's write of A was held")
		}
		h.release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := <-ydone; !errors.Is(err, store.ErrRefused) {
			t.Fatalf("after x's write of A: %v, want refused", err)
		}
	})
	t.Run("a second claim of one chain key waits for the held one, then is refused", func(t *testing.T) {
		h := newHeldWAL(t)
		k := fk("chain/out/1", "1")
		if err := h.e.ChainCommit(store.ChainPart{Puts: []store.KV{{Key: k, Value: []byte("one")}}}); err != nil {
			t.Fatal(err)
		}
		claim := func(v string) error {
			return h.e.ChainCommit(store.ChainPart{Conds: []store.Cond{{Key: k, Want: []byte("one")}}, Puts: []store.KV{{Key: k, Value: []byte(v)}}})
		}
		done := h.held(t, func() error { return claim("two") })
		second := make(chan error, 1)
		go func() { second <- claim("three") }()
		select {
		case err := <-second:
			t.Fatalf("a second claim of the held key returned %v while the first's sync was held", err)
		case <-time.After(300 * time.Millisecond):
		}
		h.release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := <-second; !errors.Is(err, store.ErrRefused) {
			t.Fatalf("the second claim: %v, want refused", err)
		}
	})
}
