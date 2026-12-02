package slice

import (
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// C5: two spends of one output sent at the same moment, through two instances (even rounds) and
// through one (odd rounds): exactly one is recorded; the loser gets the node's 409 ERR_SPENT and
// nothing of it is recorded anywhere.
func TestConflicts(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{wait: 5 * time.Minute})
		e.overlays("ov1", "ov2")
		o := e.outputs()
		rounds := pick(10, 100)
		won := map[int]int{}
		for round := 0; round < rounds; round++ {
			f, v := o.take()
			s := [2]*transaction.Transaction{e.tokenAt(f, v, 900), e.tokenAt(f, v, 800)}
			to := [2]string{"ov1", "ov2"}
			if round%2 == 1 {
				to[1] = "ov1"
			}
			beefs := [2][]byte{e.beef(s[0]), e.beef(s[1])}
			nN, bc := e.tipN(node), e.rec.count()
			n0 := map[string]int64{"ov1": e.tipN("ov1"), "ov2": e.tipN("ov2")}
			ev0 := map[string]int{"ov1": len(e.nodeEvents("ov1")), "ov2": len(e.nodeEvents("ov2"))}
			var rs [2]reply
			var wg sync.WaitGroup
			start := make(chan struct{})
			for k := 0; k < 2; k++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					r, err := e.do(t.Context(), "POST", "/@"+to[k]+"/overlay/submit", "application/octet-stream", beefs[k])
					if err != nil {
						r = reply{status: -1, body: []byte(err.Error())}
					}
					rs[k] = r
				}()
			}
			close(start)
			wg.Wait()
			w := -1
			for k := 0; k < 2; k++ {
				if rs[k].status == 200 {
					if w >= 0 {
						t.Fatalf("round %d: both recorded: %s / %s", round, rs[0], rs[1])
					}
					w = k
				}
			}
			if w < 0 {
				t.Fatalf("round %d: neither recorded: %s / %s", round, rs[0], rs[1])
			}
			l := 1 - w
			won[w]++
			if s := steakOf(t, rs[w]); !s.admits("tm_demo", 0) {
				t.Fatalf("round %d: the winner's STEAK %s", round, rs[w])
			}
			errorOf(t, rs[l], 409, "ERR_SPENT")
			e.settle("ov1", time.Minute)
			e.settle("ov2", time.Minute)
			// The node: one register entry, the winner's fact and broadcast, nothing of the loser.
			if regs := e.registers(e.entriesAfter(node, nN)); len(regs) != 1 {
				t.Fatalf("round %d: %d register entries", round, len(regs))
			}
			if e.fact(node, "chain/tx/"+hexID(s[w])) == nil || e.fact(node, "chain/tx/"+hexID(s[l])) != nil {
				t.Fatalf("round %d: the node's facts", round)
			}
			if bs := e.rec.all()[bc:]; len(bs) != 1 || !sameRaw(bs[0].Raw, s[w]) {
				t.Fatalf("round %d: broadcasts %d", round, len(bs))
			}
			// The instances: nothing of the loser.
			for _, h := range []string{"ov1", "ov2"} {
				if index(e.changedTxids(h), hexID(s[l])) >= 0 {
					t.Fatalf("round %d: %s heard the loser", round, h)
				}
				if v, _ := e.verdict(h, s[l]); v != "" {
					t.Fatalf("round %d: %s has a verdict on the loser: %q", round, h, v)
				}
			}
			if r := e.post("/@"+to[l]+"/overlay/submitted", beefs[l]); r.status != 404 {
				t.Fatalf("round %d: the loser's submitted: %s", round, r)
			}
			if to[l] != to[w] {
				if e.tipN(to[l]) != n0[to[l]] || len(e.nodeEvents(to[l])) != ev0[to[l]] {
					t.Fatalf("round %d: the loser's instance %s gained entries or events", round, to[l])
				}
			}
			if got := e.tipN(to[w]) - n0[to[w]]; got != 1 {
				t.Fatalf("round %d: the winner's instance gained %d entries", round, got)
			}
		}
		t.Logf("winner: the first spend %d times, the second %d times", won[0], won[1])
		if full() && (won[0] == 0 || won[1] == 0) {
			t.Errorf("only one spend ever won in %d rounds", rounds)
		}
		e.exactly("ov1")
		e.exactly("ov2")
		e.quiet()
	})
}

func sameRaw(raw []byte, tx *transaction.Transaction) bool { return string(raw) == string(tx.Bytes()) }
