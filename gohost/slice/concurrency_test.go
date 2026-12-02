package slice

import (
	"runtime"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// Concurrency itself, not only outcomes (wp/E1-plan.md §4): checks of one instance run beside each
// other and never behind a commit; commits of one instance run one at a time; commits of different
// instances run at the same time; reads run throughout; nothing is left for an idle instance.
func TestConcurrency(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		const k, size = 16, 32
		e := newEnv(t, b, opts{wait: 5 * time.Minute, kernels: size})
		base := runtime.NumGoroutine()
		e.overlays("ov1", "ov2")
		o := e.outputs()
		var a, bs []*transaction.Transaction
		for i := 0; i < k; i++ {
			f, v := o.take()
			a = append(a, e.token(f, v))
		}
		for i := 0; i < 4; i++ {
			f, v := o.take()
			bs = append(bs, e.token(f, v))
		}
		// One admitted token on ov1 for the reads.
		f, v := o.take()
		r0 := e.token(f, v)
		sameJSON(t, e.submit("ov1", e.beef(r0)).body, tokenSteak)
		e.settle("ov1", time.Minute)
		read := func() {
			t.Helper()
			if os := lookupOf(t, e.lookupJSON("ov1", map[string]any{"txid": hexID(r0), "outputIndex": 0, "topic": "tm_demo"})); len(os) != 1 {
				t.Fatalf("a read: %v", os)
			}
		}
		beefs := make([][]byte, k)
		for i := range beefs {
			beefs[i] = e.beef(a[i])
		}

		// (a) Both commit turns held: the node's and ov1's.
		hn, ho := e.hold(node), e.hold("ov1")
		s0 := e.h.Pool().Stats()
		nN, nO, ev0 := e.tipN(node), e.tipN("ov1"), len(e.nodeEvents("ov1"))
		chs := make([]<-chan reply, k)
		for i := range chs {
			chs[i] = e.async("ov1", beefs[i])
		}
		eventually(t, 2*time.Minute, "every check done and parked for the node's turn", func() bool {
			s := e.h.Pool().Stats()
			return s.Nested == s0.Nested+k && s.Live-s.Idle == 2 // one nested borrow each: the node's check of `register` (the gate reads nothing of the node since WP-O3)
		})
		s1 := e.h.Pool().Stats()
		if e.tipN(node) != nN || e.tipN("ov1") != nO {
			t.Fatal("a commit ran while both turns were held")
		}
		for _, ch := range chs {
			select {
			case r := <-ch:
				t.Fatalf("answered while both turns were held: %s", r)
			default:
			}
		}
		read()
		// Overlap, from the pool's counters: a kernel is made only when the idle stack is empty, so
		// at the last make every live kernel was borrowed: the checks held at least
		// Idle₀ + made − discarded kernels at once, one check holding at most two.
		made, disc := s1.Made-s0.Made, s1.Discarded-s0.Discarded
		peak := s0.Idle + made - disc
		t.Logf("(a) %d checks done with both turns held; pool %+v → %+v: at least %d kernels in checks at once (≥ %d checks)", k, s0, s1, peak, (peak+1)/2)
		if peak < 3 {
			t.Fatalf("no two checks of ov1 were seen at the same moment (idle %d, made %d, discarded %d)", s0.Idle, made, disc)
		}

		// (b) The node's turn released: the registrations commit there; ov1's callbacks wait for
		// ov1's one turn.
		hn.release()
		if err := <-hn.done; err != nil {
			t.Fatal(err)
		}
		eventually(t, 2*time.Minute, "the node recorded all", func() bool { return len(e.nodeEvents("ov1")) == ev0+k })
		if e.tipN("ov1") != nO {
			t.Fatal("ov1 committed while its turn was held")
		}
		// (c) Meanwhile another instance's commits run (ov1's writer turn is held all along).
		n2 := e.tipN("ov2")
		for _, tk := range bs {
			sameJSON(t, e.submit("ov2", e.beef(tk)).body, tokenSteak)
		}
		if got := e.tipN("ov2") - n2; got != 4 {
			t.Fatalf("ov2 logged %d while ov1's turn was held, want 4", got)
		}
		read()
		if e.tipN("ov1") != nO {
			t.Fatal("ov1 committed while its turn was held")
		}
		select {
		case <-ho.done:
			t.Fatal("ov1's held turn ended")
		default:
		}

		// ov1's turn released: its callbacks commit one at a time, in the node's order.
		ho.release()
		for i, ch := range chs {
			r := <-ch
			if s := steakOf(t, r); !s.admits("tm_demo", 0) {
				t.Fatalf("submission %d: %s", i, r)
			}
		}
		if es := e.entriesAfter("ov1", nO); len(es) != k { // one chain: consecutive n, each prev the one before
			t.Fatalf("ov1 logged %d, want %d", len(es), k)
		}
		e.exactly("ov1")
		e.exactly("ov2")
		read()
		// (e) Nothing is left for an idle instance.
		e.idle(base, size)
	})
}
