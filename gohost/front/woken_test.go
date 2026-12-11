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

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// heard: a service told every `kernel/thread/` fact (the facts in the order told).
type heard struct {
	mu sync.Mutex
	fs []store.Fact
}

func (h *heard) service() tell.Service {
	return tell.Service{Name: "heard", Patterns: []tell.Pattern{{Prefix: ThreadFacts}}, Handle: func(w *tell.Work) {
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
		if f.Name == ThreadFacts+thread.String() && len(f.Version) == 16 && binary.BigEndian.Uint64(f.Version[8:]) != 1<<63 {
			out = append(out, f)
		}
	}
	return out
}

// rowsOf: the rows of kernel/thread/<thread> on a view of a: its steps (place 0) and its markers.
func rowsOf(t *testing.T, f *Front, thread cid.Cid) (steps, marks []map[string]any) {
	t.Helper()
	if err := f.o.Pool.View(context.Background(), "a", func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": ThreadFacts + thread.String()})
		if err != nil || r.Error != "" {
			t.Fatalf("events: %v %s", err, r.Error)
		}
		rows, err := dagcbor.Decode(r.OK)
		for _, x := range rows.([]any) {
			m := x.(map[string]any)
			if m["version"].(map[string]any)["i"] == int64(0) {
				// A step: its kernel part (the settled step links it) as "part".
				p, err := c.Op("get", m["record"].(map[string]any)["kernel"])
				if err != nil || p.Error != "" {
					t.Fatalf("get: %v %s", err, p.Error)
				}
				if m["part"], err = dagcbor.Decode(p.OK); err != nil {
					t.Fatal(err)
				}
				steps = append(steps, m)
			} else {
				marks = append(marks, m)
			}
		}
		return err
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

// Kernel-app stage 3 (ruling 2): woken twice, through the tool and the due service. W (/selfwait)
// waits on its signing thread S1; S1's answer names another signing thread S2 still waiting; S1's end
// states W's marker and W runs `self`, which waits on S2. S2's answer is committed with its job's due
// call failing (the store refuses that write): the due service, told the COMMIT's save, makes it again — S2
// ends and states W's marker again, the same name and content at a later step — and W runs its next
// step (`never`, no method: it fails). Both markers are in the store and both were told; W's fourth
// step lands after the second. Each step is the due service's call, a job of its own: the test waits
// for each (until).
func TestWokenTwice(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			h := &heard{}
			f, s, ik := waitFrontWith(t, b, h.service())
			s2, answer2 := signingThread(t, f, ik)
			stranger, err := ec.NewPrivateKey()
			if err != nil {
				t.Fatal(err)
			}
			cm := commitRecord(t, f, signedRecord(t, stranger, ik, "/selfwait", encFrame(t)))
			w, _ := cm["thread"].(cid.Cid)
			until(t, "W's second step", func() bool { st, _ := rowsOf(t, f, w); return len(st) == 2 })
			steps, _ := rowsOf(t, f, w)
			end, _ := steps[1]["part"].(map[string]any)["end"].(map[string]any)
			wait, _ := end["continue"].(map[string]any)["wait"].([]any)
			s1, _ := wait[0].(cid.Cid)
			// S1's first step (kernel.sign: it waits for its answer) is its own due call.
			until(t, "S1 waiting", func() bool { st, _ := rowsOf(t, f, s1); return len(st) == 1 })
			// S1 answered with S2's id: W woken once, now waiting on S2.
			commitRecord(t, f, signedRecord(t, ik, ik, "/kernel/sign", dagcbor.MustEncode(map[string]any{"thread": s1, "frame": append([]byte{0}, s2.Bytes()...)})))
			until(t, "W's third step", func() bool { st, _ := rowsOf(t, f, w); return len(st) == 3 })
			steps, marks := rowsOf(t, f, w)
			if len(steps) != 3 || len(marks) != 1 {
				t.Fatalf("after S1: %d steps, %d markers of W", len(steps), len(marks))
			}
			// S2 answered, the first due call after its COMMIT failing: the due service makes it again, and W's.
			until(t, "S2 waiting", func() bool { st, _ := rowsOf(t, f, s2); return len(st) == 1 })
			s.mu.Lock()
			s.skip, s.fail = 1, 1
			s.mu.Unlock()
			commitRecord(t, f, answer2)
			until(t, "W's fourth step", func() bool { st, _ := rowsOf(t, f, w); return len(st) == 4 })
			steps, marks = rowsOf(t, f, w)
			if len(marks) != 2 || !marks[0]["id"].(cid.Cid).Equals(w) || !marks[1]["id"].(cid.Cid).Equals(w) {
				t.Fatalf("W's markers: %v", marks)
			}
			v := func(r map[string]any) int64 { return r["version"].(map[string]any)["tick"].(int64) }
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
