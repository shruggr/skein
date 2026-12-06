//go:build step5

// Not built: step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet (apptest.NotPorted).
// These tests drove the app over the chain node, which is gone (plan-chain-slice-go.md G5); they come
// back, ported or removed, with the app.

package slice

import (
	"encoding/json"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// lat: latencies, reported as p50 / p99 / max.
type lat struct {
	mu sync.Mutex
	ds []time.Duration
}

func (l *lat) add(d time.Duration) { l.mu.Lock(); l.ds = append(l.ds, d); l.mu.Unlock() }

func (l *lat) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.ds) == 0 {
		return "none"
	}
	ds := append([]time.Duration(nil), l.ds...)
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	q := func(p float64) time.Duration { return ds[int(p*float64(len(ds)-1))] }
	return q(0.5).String() + " / " + q(0.99).String() + " / " + ds[len(ds)-1].String() + " (" + itoa(len(ds)) + " reads)"
}

func itoa(n int) string { return strconv.Itoa(n) }

// reader: one lookup on h, checked: the point query of tk, or (list) the topic's whole list of want.
func (e *env) reader(t *testing.T, h string, tk *transaction.Transaction, want int, list bool, l *lat) {
	var q map[string]any
	if list {
		q = map[string]any{"topic": "tm_demo"}
	} else {
		q = map[string]any{"txid": hexID(tk), "outputIndex": 0, "topic": "tm_demo"}
	}
	b, _ := json.Marshal(map[string]any{"service": "ls_demo", "query": q})
	r, err := e.do(t.Context(), "POST", "/@"+h+"/overlay/lookup", "application/json", b)
	if err != nil {
		t.Errorf("lookup on %s: %v", h, err)
		return
	}
	l.add(r.got.Sub(r.sent))
	var a struct {
		Type    string   `json:"type"`
		Outputs []output `json:"outputs"`
	}
	if r.status != 200 || json.Unmarshal(r.body, &a) != nil || a.Type != "output-list" {
		t.Errorf("lookup %v on %s: %s", q, h, r)
		return
	}
	if list && len(a.Outputs) != want || !list && len(a.Outputs) != 1 {
		t.Errorf("lookup %v on %s: %d outputs", q, h, len(a.Outputs))
	}
}

// readers: n lookups from c clients.
func (e *env) readers(t *testing.T, c, n int, f func(i int)) {
	var wg sync.WaitGroup
	var next atomic.Int64
	for k := 0; k < c; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				f(i)
			}
		}()
	}
	wg.Wait()
}

// C7: reads never wait for commits. The "slow topic program" of section C is a held commit turn:
// a commit that lasts as long as the test wants.
func TestReadsDoNotWait(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{wait: 5 * time.Minute})
		e.overlays("ov1", "ov2")
		o := e.outputs()
		var t1, t2 []*transaction.Transaction
		for i := 0; i < 16; i++ {
			f, v := o.take()
			t1 = append(t1, e.token(f, v))
		}
		for i := 0; i < 4; i++ {
			f, v := o.take()
			t2 = append(t2, e.token(f, v))
		}
		more := make([][]byte, 36)
		for i := range more {
			f, v := o.take()
			more[i] = e.beef(e.token(f, v))
		}
		for _, tk := range t1 {
			sameJSON(t, e.submit("ov1", e.beef(tk)).body, tokenSteak)
		}
		for _, tk := range t2 {
			sameJSON(t, e.submit("ov2", e.beef(tk)).body, tokenSteak)
		}
		var idle, heldL, loaded lat
		e.readers(t, 8, 200, func(i int) { e.reader(t, "ov1", t1[i%16], 16, false, &idle) })

		// Both turns held: ov1's (its callbacks cannot commit) and the node's (no registration can).
		hn, ho := e.hold(node), e.hold("ov1")
		var pending []<-chan reply
		for _, bf := range more[:4] {
			pending = append(pending, e.async("ov1", bf))
		}
		nN, nO := e.tipN(node), e.tipN("ov1")
		e.readers(t, 8, 250, func(i int) {
			switch {
			case i < 150:
				e.reader(t, "ov1", t1[i%16], 16, false, &heldL)
			case i < 200:
				e.reader(t, "ov1", nil, 16, true, &heldL)
			default:
				e.reader(t, "ov2", t2[i%4], 4, false, &heldL)
			}
		})
		os := lookupOf(t, e.lookupJSON("ov1", map[string]any{"txid": hexID(t1[3]), "outputIndex": 0, "topic": "tm_demo"}))
		if sub := e.verifyBEEF(bytesOf(os[0].Beef)); !sameTx(sub, t1[3]) {
			t.Fatal("the lookup's subject")
		}
		select {
		case <-hn.done:
			t.Fatal("the node's held turn ended")
		case <-ho.done:
			t.Fatal("ov1's held turn ended")
		default:
		}
		for _, ch := range pending {
			select {
			case r := <-ch:
				t.Fatalf("a submission was answered while the turns were held: %s", r)
			default:
			}
		}
		if e.tipN(node) != nN || e.tipN("ov1") != nO {
			t.Fatal("a commit ran while the turns were held")
		}

		// Released: the 4 and 32 more commit while 8 clients read.
		hn.release()
		ho.release()
		stop := make(chan struct{})
		var rw sync.WaitGroup
		for k := 0; k < 8; k++ {
			rw.Add(1)
			go func() {
				defer rw.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					e.reader(t, "ov1", t1[(i+k)%16], 0, false, &loaded)
				}
			}()
		}
		var sw sync.WaitGroup
		for k := 0; k < 8; k++ {
			sw.Add(1)
			go func() {
				defer sw.Done()
				for i := 4 + k; i < 36; i += 8 {
					if r := e.submit("ov1", more[i]); r.status != 200 {
						t.Errorf("a submission under reads: %s", r)
					}
				}
			}()
		}
		for _, ch := range pending {
			if r := <-ch; r.status != 200 {
				t.Errorf("a held submission: %s", r)
			}
		}
		sw.Wait()
		close(stop)
		rw.Wait()
		t.Logf("lookups p50 / p99 / max: idle %v; both turns held %v; under commits %v", &idle, &heldL, &loaded)
		e.exactly("ov1")
		e.exactly("ov2")
		e.quiet()
	})
}
