package front

import (
	"bytes"
	"context"
	"encoding/binary"
	"sync"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// heard: a service told every `kernel/thread/` fact (the facts in the order told).
type heard struct {
	mu sync.Mutex
	fs []store.Fact
}

func (h *heard) service() tell.Service {
	return tell.Service{Name: "heard", Patterns: []tell.Pattern{{Prefix: store.ThreadFacts}}, Handle: func(w *tell.Work) {
		h.mu.Lock()
		h.fs = append(h.fs, w.Facts...)
		h.mu.Unlock()
		w.Done()
	}}
}

// markers: the facts told naming thread at a place > 0 (its markers), in the order told.
func (h *heard) markers(thread cid.Cid) []store.Fact {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []store.Fact
	for _, f := range h.fs {
		if f.Name == store.ThreadFacts+thread.String() && len(f.Version) == 16 && binary.BigEndian.Uint64(f.Version[8:]) != 1<<63 {
			out = append(out, f)
		}
	}
	return out
}

// row: one row of kernel/thread/<thread>; a step's (place 0) with its kernel part (the settled step
// links it) as part.
type row struct {
	store.FactAt
	part map[string]any
}

// rowsOf: the rows of kernel/thread/<thread> on a view of a: its steps (place 0) and its markers.
func rowsOf(t *testing.T, f *Front, thread cid.Cid) (steps, marks []row) {
	t.Helper()
	name := store.ThreadFacts + thread.String()
	if err := f.o.Pool.View(context.Background(), "a", func(v store.View) error {
		fs, err := store.Under(v, name)
		if err != nil {
			return err
		}
		for _, x := range fs {
			if x.Name != name {
				continue
			}
			if x.I != 0 {
				marks = append(marks, row{FactAt: x})
				continue
			}
			st, err := store.ReadStep(v, x.Record)
			if err != nil {
				return err
			}
			part, err := recordOn(v, st.Kernel)
			if err != nil {
				return err
			}
			steps = append(steps, row{FactAt: x, part: part})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return steps, marks
}

// encFrame: go-sdk's encrypt frame (a BRC-100 frame the kernel hands its signing thread and does not
// verify the answer of).
func encFrame(t *testing.T) []byte {
	t.Helper()
	c := &captured{}
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = (&substrates.WalletWireTransceiver{Wire: c}).Encrypt(context.Background(), wallet.EncryptArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "certificate field encryption"},
		KeyID:      "f1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: k.PubKey()}}, Plaintext: []byte("a field")}, "")
	if c.frame == nil {
		t.Fatal("go-sdk made no frame")
	}
	return c.frame
}

// Kernel-app stage 3 (ruling 2): woken twice, through the due service. W (/selfwait) waits on its
// signing thread S1; the wallet's answer to S1 (scripted: an encrypt result) names another signing
// thread S2, launched before with its step held (the store refuses it); S1's end states W's marker
// and W runs `self`, which waits on S2 — each step the due service's call, a job of its own (the test
// waits for them: until). Released, S2's step is landed by the due service (its call was refused):
// S2 ends and states W's marker again, the same name and content at a later step — and W runs its
// next step (`never`, no method: it fails). Both markers are in the store and both were told; W's
// fourth step lands after the second.
func TestWokenTwice(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			h := &heard{}
			f, s, ik := waitFrontWith(t, b, h.service())
			s2, release2 := signingThread(t, f, s, ik)
			s.mu.Lock()
			s.reply = append([]byte{0}, s2.Bytes()...)
			s.mu.Unlock()
			stranger, err := ec.NewPrivateKey()
			if err != nil {
				t.Fatal(err)
			}
			w := commitRecord(t, f, signedRecord(t, stranger, ik, "/selfwait", encFrame(t))).Thread
			// S1 answered with S2's id: W woken once, now waiting on S2 (W's three steps, S1's between).
			until(t, "W's third step", func() bool { st, _ := rowsOf(t, f, w); return len(st) == 3 })
			steps, marks := rowsOf(t, f, w)
			if len(steps) != 3 || len(marks) != 1 {
				t.Fatalf("after S1: %d steps, %d markers of W", len(steps), len(marks))
			}
			end, _ := steps[2].part["end"].(map[string]any)
			if wait, _ := end["continue"].(map[string]any)["wait"].([]any); len(wait) != 1 || !s2.Equals(wait[0].(cid.Cid)) {
				t.Fatalf("W's third step waits on %v, want S2", end)
			}
			release2()
			until(t, "W's fourth step", func() bool { st, _ := rowsOf(t, f, w); return len(st) == 4 })
			steps, marks = rowsOf(t, f, w)
			if len(marks) != 2 || !marks[0].Record.Equals(w) || !marks[1].Record.Equals(w) {
				t.Fatalf("W's markers: %v", marks)
			}
			v := func(r row) int64 { return r.Tick }
			if v(marks[0]) >= v(marks[1]) || v(steps[3]) <= v(marks[1]) {
				t.Fatalf("ticks: markers %d, %d; W's fourth step %d", v(marks[0]), v(marks[1]), v(steps[3]))
			}
			until(t, "both markers told", func() bool { return len(h.markers(w)) == 2 })
			if m := h.markers(w); bytes.Equal(m[0].Version, m[1].Version) || !m[0].Record.Equals(m[1].Record) {
				t.Fatalf("told: %+v", m)
			}
		})
	}
}
