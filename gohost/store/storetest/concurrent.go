package storetest

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shruggr/skein/gohost/store"
)

// RunConcurrent: the contract under many goroutines (run it with -race).
func RunConcurrent(t *testing.T, eng Engine) {
	runChainConcurrent(t, eng)
	runReadsConcurrent(t, eng)
	runSavesConcurrent(t, eng)
	t.Run("many sets commit while views read every block their state reaches", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		const sets, steps, readers = 24, 25, 3
		var wg sync.WaitGroup
		errs := make(chan error, sets*(readers+1))
		for i := 0; i < sets; i++ {
			name := fmt.Sprint("inst-", i)
			done := make(chan struct{})
			wg.Add(1)
			go func() { // the writer: two saves a step
				defer wg.Done()
				defer close(done)
				w, err := e.Writer(name)
				if err != nil {
					errs <- err
					return
				}
				s, err := NewStream(w, w, uint64(i)+1)
				if err != nil {
					errs <- err
					return
				}
				for k := 0; k < steps; k++ {
					if err := s.Step(); err != nil {
						errs <- fmt.Errorf("%s step %d: %w", name, k, err)
						return
					}
				}
			}()
			for r := 0; r < readers; r++ {
				wg.Add(1)
				go func() { // a reader: whatever state a view is at, everything it reaches is there
					defer wg.Done()
					for {
						select {
						case <-done:
							return
						default:
						}
						v, err := e.View(name)
						if err != nil {
							errs <- err
							return
						}
						at, err := At(v)
						if err == nil && at != nil {
							if _, err = Verify(v, at); err != nil {
								err = fmt.Errorf("%s: the view at %x: %w", name, at, err)
							}
						}
						v.Close()
						if err != nil {
							errs <- err
							return
						}
					}
				}()
			}
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		for i := 0; i < sets; i++ {
			v, err := e.View(fmt.Sprint("inst-", i))
			must(t, err)
			at, err := At(v)
			must(t, err)
			st, err := Verify(v, at)
			must(t, err)
			v.Close()
			if st.N != steps-1 || st.Kind != '2' {
				t.Fatalf("inst-%d ended at entry %d state %c", i, st.N, st.Kind)
			}
		}
	})

	t.Run("one view shared by many goroutines", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		w := writer(t, e, "a")
		s, err := NewStream(w, w, 9)
		must(t, err)
		for k := 0; k < 10; k++ {
			must(t, s.Step())
		}
		v := view(t, e, "a")
		defer v.Close()
		at, err := At(v)
		must(t, err)
		var wg sync.WaitGroup
		var bad atomic.Value
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < 20; k++ {
					if _, err := Verify(v, at); err != nil {
						bad.Store(err)
						return
					}
				}
			}()
		}
		wg.Wait()
		if err, _ := bad.Load().(error); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("one block put by many sets at once", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		c, d := blk("everyone's")
		var wg sync.WaitGroup
		errs := make(chan error, 32)
		for g := 0; g < 32; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w, err := e.Writer(fmt.Sprint("s", g))
				if err == nil {
					if g%2 == 0 {
						err = w.Put(c, d)
					} else {
						err = move(w, StreamTip, c, d)
					}
				}
				if err != nil {
					errs <- err
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		for g := 0; g < 32; g++ {
			wantGet(t, view(t, e, fmt.Sprint("s", g)), c, d)
		}
	})

	t.Run("two writers of one set race on one read: the store's condition lets exactly one chain win", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		const per = 60
		type win struct{ from, to string }
		var mu sync.Mutex
		var wins []win
		var moved atomic.Int64
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w, err := e.Writer("a")
				if err != nil {
					errs <- err
					return
				}
				for k := 0; k < per; k++ {
					cur, err := ReadTip(w, StreamTip)
					if err != nil {
						errs <- err
						return
					}
					next := RawCID([]byte(fmt.Sprint(g, "/", k)))
					err = moveFrom(w, StreamTip, next, cur, []byte(fmt.Sprint(g, "/", k)))
					switch {
					case err == nil:
						mu.Lock()
						wins = append(wins, win{string(cur.CID), string(next)})
						mu.Unlock()
					case errors.Is(err, store.ErrRefused):
						moved.Add(1)
					default:
						errs <- err
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		// Every win moved from the previous winner's value: one chain from "absent" to the tip.
		from := map[string]string{}
		for _, x := range wins {
			if _, dup := from[x.from]; dup {
				t.Fatalf("two moves both won from %x", x.from)
			}
			from[x.from] = x.to
		}
		at, n := "", 0
		for {
			nx, ok := from[at]
			if !ok {
				break
			}
			at, n = nx, n+1
		}
		if n != len(wins) {
			t.Fatalf("the winners do not form one chain: %d of %d", n, len(wins))
		}
		wantTip(t, writer(t, e, "a"), StreamTip, []byte(at))
		wantViewTip(t, e, "a", []byte(at))
		t.Logf("%d moves won, %d refused (ErrRefused, own)", len(wins), moved.Load())
	})

	t.Run("records from many goroutines", func(t *testing.T) {
		e := eng.New(t)
		defer e.Close()
		var wg sync.WaitGroup
		errs := make(chan error, 32)
		for g := 0; g < 32; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				k := RecordKey(fmt.Sprint("h", g))
				if err := e.PutRecords(store.KV{Key: k, Value: []byte(fmt.Sprint(g))}); err != nil {
					errs <- err
					return
				}
				v, ok, err := e.Record(k)
				if err != nil || !ok || string(v) != fmt.Sprint(g) {
					errs <- fmt.Errorf("record %d: %q %v %v", g, v, ok, err)
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		n := 0
		must(t, e.ScanRecords([]byte{'r'}, func(k, v []byte) error { n++; return nil }))
		if n != 32 {
			t.Fatalf("%d records", n)
		}
	})
}
