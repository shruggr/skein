package slice

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/host"
)

// The measurements (wp/E1-plan.md §5): reported, not a gate. Run only with SKEIN_E1_MEASURE=1:
//
//	SKEIN_E1_MEASURE=1 SKEIN_E1_OUT=<file> go test -tags wasmtime -run '^$' -bench BenchmarkE1 -benchtime 1x -timeout 3h ./slice/
//
// Every home is on the real disk (/var/tmp/skein-e1-*, removed afterwards). Each result is one
// line `E1RESULT <backend> <name> <value> <unit> <what it is the median of>`.

const runs = 3 // each throughput point: the median of this many runs

func measuring(b *testing.B) {
	if os.Getenv("SKEIN_E1_MEASURE") != "1" {
		b.Skip("SKEIN_E1_MEASURE=1 runs the measurements")
	}
}

func result(b *testing.B, backend, name string, v float64, unit, of string) {
	emit(b, fmt.Sprintf("E1RESULT\t%s\t%s\t%.4g\t%s\t%s", backend, name, v, unit, of))
}

var emitMu sync.Mutex

// emit: a result line, logged and appended to $SKEIN_E1_OUT (a benchmark's log is cut short).
func emit(b *testing.B, line string) {
	b.Log(line)
	if out := os.Getenv("SKEIN_E1_OUT"); out != "" {
		emitMu.Lock()
		defer emitMu.Unlock()
		f, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintln(f, line)
			f.Close()
		}
	}
}

func median(xs []float64) float64 {
	ys := append([]float64(nil), xs...)
	sort.Float64s(ys)
	if len(ys) == 0 {
		return 0
	}
	return ys[len(ys)/2]
}

func durMedian(ds []time.Duration) time.Duration {
	ys := append([]time.Duration(nil), ds...)
	sort.Slice(ys, func(i, j int) bool { return ys[i] < ys[j] })
	if len(ys) == 0 {
		return 0
	}
	return ys[len(ys)/2]
}

// rss: VmRSS and VmHWM of this process, bytes.
func rss() (int64, int64) {
	b, _ := os.ReadFile("/proc/self/status")
	var r, h int64
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			switch f[0] {
			case "VmRSS:":
				r = n << 10
			case "VmHWM:":
				h = n << 10
			}
		}
	}
	return r, h
}

// settledRSS: RSS after a GC and returning freed memory to the OS.
func settledRSS() int64 {
	runtime.GC()
	debug.FreeOSMemory()
	r, _ := rss()
	return r
}

// storeSize: the apparent size of <home>/store (btrfs compresses: du would understate).
func storeSize(home string) int64 {
	var n int64
	filepath.Walk(filepath.Join(home, host.StoreDir), func(_ string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			n += info.Size()
		}
		return nil
	})
	return n
}

func timeOf(x any) time.Time {
	a, _ := x.([]any)
	if len(a) != 2 {
		return time.Time{}
	}
	s, _ := a[0].(int64)
	ns, _ := a[1].(int64)
	return time.Unix(s, ns)
}

// burst: m submissions by g submitters, each token to its instance; the wall time; the replies.
func (e *env) burst(b *testing.B, g int, toks []*transaction.Transaction, to []string) (time.Duration, []reply) {
	beefs := make([][]byte, len(toks))
	for i := range toks {
		beefs[i] = e.beef(toks[i])
	}
	rs := make([]reply, len(toks))
	var next atomic.Int64
	var wg sync.WaitGroup
	t0 := time.Now()
	for k := 0; k < g; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(toks) {
					return
				}
				r, err := e.do(context.Background(), "POST", "/@"+to[i]+"/overlay/submit", "application/octet-stream", beefs[i])
				if err != nil || r.status != 200 {
					b.Errorf("submission %d: %v %s", i, err, r)
				}
				rs[i] = r
			}
		}()
	}
	wg.Wait()
	return time.Since(t0), rs
}

// hops: the four observable segments of each submission (wp/E1-plan.md M2): [send → the node's
// register arrival time] [→ the broadcaster's call (the node's commit saved)] [→ the callback's
// arrival time (delivery's offer)] [→ the answer received].
func (e *env) hops(toks []*transaction.Transaction, to []string, rs []reply, nN int64, bc int) [4][]time.Duration {
	var out [4][]time.Duration
	regAt := map[string]time.Time{} // txid → the node entry's time
	bcs := e.rec.all()[bc:]
	regs := []entry{}
	for _, x := range e.entriesAfter(node, nN) {
		if p := e.payload(node, x); p != nil && p["path"] == "/chain/register" {
			regs = append(regs, x)
		}
	}
	bcAt := map[string]time.Time{}
	for i, s := range bcs {
		tx, err := transaction.NewTransactionFromBytes(s.Raw)
		if err != nil {
			continue
		}
		bcAt[tx.TxID().String()] = s.At
		if i < len(regs) { // one node commit per registration: entries and broadcasts in the same order
			regAt[tx.TxID().String()] = timeOf(regs[i].m["time"])
		}
	}
	offAt := map[string]time.Time{}
	seen := map[string]bool{}
	for _, h := range to {
		if seen[h] {
			continue
		}
		seen[h] = true
		byPlace := map[chain.Place]time.Time{}
		for _, x := range e.entriesAfter(h, -1) {
			if x.name() == callback {
				if p, ok := placeOf(x.door()["place"]); ok {
					byPlace[p] = timeOf(x.m["time"])
				}
			}
		}
		for _, r := range e.nodeEvents(h) {
			for _, c := range r.record["changes"].([]any) {
				offAt[c.(map[string]any)["txid"].(string)] = byPlace[r.place]
			}
		}
	}
	for i, tk := range toks {
		id := hexID(tk)
		a, bb, c := regAt[id], bcAt[id], offAt[id]
		if a.IsZero() || bb.IsZero() || c.IsZero() {
			continue
		}
		out[0] = append(out[0], a.Sub(rs[i].sent))
		out[1] = append(out[1], bb.Sub(a))
		out[2] = append(out[2], c.Sub(bb))
		out[3] = append(out[3], rs[i].got.Sub(c))
	}
	return out
}

// tokensFor: m fresh tokens (headers taken), each to a random instance of hs.
func (e *env) tokensFor(o *outs, m int, hs []string, rng *rand.Rand) ([]*transaction.Transaction, []string) {
	toks := make([]*transaction.Transaction, m)
	to := make([]string, m)
	for i := range toks {
		f, v := o.take()
		toks[i] = e.token(f, v)
		to[i] = hs[rng.Intn(len(hs))]
	}
	return toks, to
}

// readRate: reads/s of f by c clients over d.
func readRate(c int, d time.Duration, f func(k, i int)) float64 {
	var n atomic.Int64
	stop := time.Now().Add(d)
	var wg sync.WaitGroup
	t0 := time.Now()
	for k := 0; k < c; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; time.Now().Before(stop); i++ {
				f(k, i)
				n.Add(1)
			}
		}()
	}
	wg.Wait()
	return float64(n.Load()) / time.Since(t0).Seconds()
}

// pointRead: one point lookup of tk on h (errors counted by the caller's b).
func (e *env) pointRead(b *testing.B, h string, tk *transaction.Transaction) {
	r, err := e.do(context.Background(), "POST", "/@"+h+"/overlay/lookup", "application/json",
		[]byte(fmt.Sprintf(`{"service":"ls_demo","query":{"txid":%q,"outputIndex":0,"topic":"tm_demo"}}`, hexID(tk))))
	if err != nil || r.status != 200 {
		b.Errorf("a read: %v %s", err, r)
	}
}

func BenchmarkE1(b *testing.B) {
	measuring(b)
	for _, be := range enginetest.Backends() {
		b.Run(be.Name, func(b *testing.B) { measureBackend(b, be) })
	}
}

func measureBackend(b *testing.B, be enginetest.Backend) {
	rng := rand.New(rand.NewSource(1))
	name := be.Name
	gs := []int{1, 2, 4, 8, 16}
	const perRun = 200
	report := func(what string, ds [4][]time.Duration) {
		labels := []string{"send→node arrival (front, ov view, gate)", "node arrival→node commit saved (node check, node turn, node commit)",
			"node commit→callback offer (wake, marker, page, blocks)", "callback offer→answer (ov turn, callback check+commit, answer read, HTTP)"}
		for i, l := range labels {
			result(b, name, what+" hop "+l, float64(durMedian(ds[i]).Microseconds()), "µs", strconv.Itoa(len(ds[i]))+" submissions")
		}
	}

	// ---------------------------------------------------------------- the 1,000-instance home
	dir := diskDir(b)
	e := newEnv(b, be, opts{home: filepath.Join(dir, "home"), wait: 10 * time.Minute})
	e.stop()
	size0 := storeSize(e.cfg.Home)
	e.start()
	hs := names(1000)
	t0 := time.Now()
	e.overlays(hs...)
	result(b, name, "make 1,000 instances (GOMAXPROCS at a time)", time.Since(t0).Seconds(), "s", "1 run")
	e.stop()
	size1 := storeSize(e.cfg.Home)
	result(b, name, "disk per instance", float64(size1-size0)/1000, "B", "1 run (1,000 instances)")
	var starts []float64
	for i := 0; i < runs; i++ {
		t0 = time.Now()
		e.start()
		starts = append(starts, time.Since(t0).Seconds())
		if i < runs-1 {
			e.stop()
		}
	}
	result(b, name, "start on a home with 1,000 instances (nothing pending)", median(starts), "s", strconv.Itoa(runs)+" starts")
	result(b, name, "RSS idle with 1,000 instances (after a start)", float64(settledRSS())/(1<<20), "MiB", "1 sample")

	o := e.outputs()
	// M1 over 1,000 instances (and the load's RSS, sampled).
	var peak atomic.Int64
	sampling := make(chan struct{})
	go func() {
		for {
			select {
			case <-sampling:
				return
			case <-time.After(50 * time.Millisecond):
				if r, _ := rss(); r > peak.Load() {
					peak.Store(r)
				}
			}
		}
	}()
	admittedIn := map[string]*transaction.Transaction{}
	regsBefore := int64(0)
	nReg := 0
	for _, g := range gs {
		var rates []float64
		var all [4][]time.Duration
		for r := 0; r < runs; r++ {
			toks, to := e.tokensFor(o, perRun, hs, rng)
			nN, bc := e.tipN(node), e.rec.count()
			d, rs := e.burst(b, g, toks, to)
			rates = append(rates, float64(perRun)/d.Seconds())
			nReg += perRun
			hp := e.hops(toks, to, rs, nN, bc)
			for i := range all {
				all[i] = append(all[i], hp[i]...)
			}
			for i := range toks {
				admittedIn[to[i]] = toks[i]
			}
		}
		result(b, name, fmt.Sprintf("submissions/s, 1,000 instances, %d submitters", g), median(rates), "/s", strconv.Itoa(runs)+" runs of 200")
		report(fmt.Sprintf("1,000 instances, %d submitters,", g), all)
	}
	close(sampling)
	result(b, name, "RSS peak under load (1,000 instances, up to 16 submitters)", float64(peak.Load())/(1<<20), "MiB", "max of 50 ms samples")
	_ = regsBefore

	// M3 across 1,000 instances (a random instance holding a token).
	var with []string
	for h := range admittedIn {
		with = append(with, h)
	}
	sort.Strings(with)
	for _, c := range gs {
		var rates []float64
		for r := 0; r < runs; r++ {
			rates = append(rates, readRate(c, 3*time.Second, func(k, i int) {
				h := with[(k*7919+i*104729)%len(with)]
				e.pointRead(b, h, admittedIn[h])
			}))
		}
		result(b, name, fmt.Sprintf("reads/s (point lookup) across 1,000 instances, %d clients", c), median(rates), "/s", strconv.Itoa(runs)+" runs of 3 s")
	}

	// M8 per pooled kernel: Live up from a fresh start.
	e.stop()
	e.start()
	r0 := settledRSS()
	l0 := e.h.Pool().Stats().Live
	readRate(16, 2*time.Second, func(k, i int) { h := with[k%len(with)]; e.pointRead(b, h, admittedIn[h]) })
	r1 := settledRSS()
	l1 := e.h.Pool().Stats().Live
	if l1 > l0 {
		result(b, name, fmt.Sprintf("RSS per pooled kernel (Live %d → %d)", l0, l1), float64(r1-r0)/float64(l1-l0)/(1<<20), "MiB", "1 sample")
	}
	st := e.h.Pool().Stats()
	result(b, name, "pool after 16 concurrent readers: kernels made / discarded", float64(st.Made), "made", fmt.Sprintf("discarded %d", st.Discarded))

	// M5 deliveries: one proof → N `mined` events, N = 100 and 1,000.
	for _, n := range []int{100, 1000} {
		var rates []float64
		for r := 0; r < runs; r++ {
			f, v := o.take()
			tk := e.token(f, v)
			bf := e.beef(tk)
			var wg sync.WaitGroup
			var next atomic.Int64
			for k := 0; k < 16; k++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						i := int(next.Add(1)) - 1
						if i >= n {
							return
						}
						if r, err := e.do(context.Background(), "POST", "/@"+hs[i]+"/overlay/submit", "application/octet-stream", bf); err != nil || r.status != 200 {
							b.Errorf("shared token to %s: %v %s", hs[i], err, r)
						}
					}
				}()
			}
			wg.Wait()
			nReg += n
			proof := e.mine(tk)
			e.headers(proof)
			if _, err := e.h.Chain().OfferProof(context.Background(), chain.Proof{Txid: hexID(tk), Path: tk.MerklePath.Bytes()}); err != nil {
				b.Fatal(err)
			}
			t0 := time.Now()
			var sw sync.WaitGroup
			for i := 0; i < n; i++ {
				sw.Add(1)
				go func() {
					defer sw.Done()
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
					defer cancel()
					if _, err := e.h.Deliver().WaitLatest(ctx, addr(hs[i])); err != nil {
						b.Error(err)
					}
				}()
			}
			sw.Wait()
			rates = append(rates, float64(n)/time.Since(t0).Seconds())
			if n == 1000 && r == runs-1 {
				// M9 with pending: a proof to 1,000 watchers, then at once a stop and a start.
				f2, v2 := o.take()
				t2 := e.token(f2, v2)
				b2 := e.beef(t2)
				for i := 0; i < n; i++ {
					if r, err := e.do(context.Background(), "POST", "/@"+hs[i]+"/overlay/submit", "application/octet-stream", b2); err != nil || r.status != 200 {
						b.Errorf("shared token 2: %v %s", err, r)
					}
				}
				nReg += n
				e.headers(e.mine(t2))
				if _, err := e.h.Chain().OfferProof(context.Background(), chain.Proof{Txid: hexID(t2), Path: t2.MerklePath.Bytes()}); err != nil {
					b.Fatal(err)
				}
				e.stop()
				stopAt := time.Now()
				t0 := time.Now()
				e.start()
				startD := time.Since(t0)
				pending := 0
				for i := 0; i < n; i++ {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
					e.h.Deliver().WaitLatest(ctx, addr(hs[i]))
					cancel()
					es := e.entriesAfter(hs[i], e.tipN(hs[i])-1)
					if len(es) == 1 && timeOf(es[0].m["time"]).After(stopAt) {
						pending++
					}
				}
				result(b, name, fmt.Sprintf("start on a home with 1,000 instances, %d events pending at the stop", pending), startD.Seconds(), "s", "1 start")
				result(b, name, "…then every pending event delivered after", time.Since(t0).Seconds(), "s", "1 start")
			}
		}
		result(b, name, fmt.Sprintf("deliveries/s, one proof to %d watchers", n), median(rates), "/s", strconv.Itoa(runs)+" runs")
	}
	e.stop()
	size2 := storeSize(e.cfg.Home)
	result(b, name, "disk per registration", float64(size2-size1)/float64(nReg), "B", fmt.Sprintf("1 run (%d registrations)", nReg))

	// ---------------------------------------------------------------- one instance, 100 instances, the cache
	for _, spread := range []int{1, 100} {
		dir := diskDir(b)
		e := newEnv(b, be, opts{home: filepath.Join(dir, "home"), wait: 10 * time.Minute})
		hs := names(spread)
		e.overlays(hs...)
		o := e.outputs()
		caches := []int64{0}
		if spread == 100 {
			caches = []int64{8 << 20, 128 << 20, 256 << 20}
		}
		for _, cache := range caches {
			if cache != 0 {
				e.stop()
				e.cfg.Cache = cache
				e.start()
			}
			label := fmt.Sprintf("%d instance(s)", spread)
			if cache != 0 {
				label += fmt.Sprintf(", cache %d MiB", cache>>20)
			}
			points := gs
			if spread == 100 && cache != 128<<20 {
				points = []int{8}
			}
			var last *transaction.Transaction
			for _, g := range points {
				var rates []float64
				var all [4][]time.Duration
				for r := 0; r < runs; r++ {
					toks, to := e.tokensFor(o, perRun, hs, rng)
					nN, bc := e.tipN(node), e.rec.count()
					d, rs := e.burst(b, g, toks, to)
					rates = append(rates, float64(perRun)/d.Seconds())
					hp := e.hops(toks, to, rs, nN, bc)
					for i := range all {
						all[i] = append(all[i], hp[i]...)
					}
					last = toks[0]
					if spread == 100 {
						last = nil
					}
				}
				result(b, name, fmt.Sprintf("submissions/s, %s, %d submitters", label, g), median(rates), "/s", strconv.Itoa(runs)+" runs of 200")
				report(fmt.Sprintf("%s, %d submitters,", label, g), all)
			}
			// M3 reads on one instance (and at each cache size on 100: ov0).
			if last == nil {
				f, v := o.take()
				last = e.token(f, v)
				e.submit(hs[0], e.beef(last))
			}
			for _, c := range points {
				var rates []float64
				for r := 0; r < runs; r++ {
					rates = append(rates, readRate(c, 3*time.Second, func(int, int) { e.pointRead(b, hs[0], last) }))
				}
				result(b, name, fmt.Sprintf("reads/s (point lookup) on one instance, %s, %d clients", label, c), median(rates), "/s", strconv.Itoa(runs)+" runs of 3 s")
			}
		}
		if spread == 1 {
			// The floor (a read row reading no chain state) and the topic list at 10 outputs.
			e.overlays("ten", "big")
			var ten []*transaction.Transaction
			for i := 0; i < 10; i++ {
				f, v := o.take()
				tk := e.token(f, v)
				ten = append(ten, tk)
				e.submit("ten", e.beef(tk))
			}
			for _, c := range []int{1, 8} {
				var fl, li []float64
				for r := 0; r < runs; r++ {
					fl = append(fl, readRate(c, 3*time.Second, func(int, int) {
						if r := e.get("/@ten/overlay/listTopicManagers"); r.status != 200 {
							b.Errorf("listTopicManagers: %s", r)
						}
					}))
					li = append(li, readRate(c, 3*time.Second, func(int, int) {
						if r := e.lookupJSON("ten", map[string]any{"topic": "tm_demo"}); r.status != 200 {
							b.Errorf("list: %s", r)
						}
					}))
				}
				result(b, name, fmt.Sprintf("reads/s /overlay/listTopicManagers (no chain read), %d clients", c), median(fl), "/s", strconv.Itoa(runs)+" runs of 3 s")
				result(b, name, fmt.Sprintf("reads/s topic list of 10 outputs, %d clients", c), median(li), "/s", strconv.Itoa(runs)+" runs of 3 s")
			}
			// M4 a small and a large state: the point lookup on `ten` and on `big` (10,000 admitted).
			big := e.outputs()
			var bt *transaction.Transaction
			for done := 0; done < 10000; {
				m := 400
				toks, to := e.tokensFor(big, m, []string{"big"}, rng)
				e.burst(b, 8, toks, to)
				done += m
				bt = toks[0]
			}
			for _, x := range []struct {
				h  string
				tk *transaction.Transaction
			}{{"ten", ten[0]}, {"big", bt}} {
				var ds []time.Duration
				for i := 0; i < 300; i++ {
					t0 := time.Now()
					e.pointRead(b, x.h, x.tk)
					ds = append(ds, time.Since(t0))
				}
				result(b, name, "one point lookup on "+map[string]string{"ten": "an instance with 10 admitted", "big": "an instance with 10,000 admitted"}[x.h], float64(durMedian(ds).Microseconds()), "µs", "300 reads")
			}
		}
		e.stop()
	}
	_ = cid.Undef
}
