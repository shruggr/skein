package slice

// The header follower (agent-env plans/opns-overlay/plan-real-chain.md 2b, 2e; build-real-chain-1.md
// 1a) end to end: the whole host as host.Start makes it, the real kernel, the host's chain service, the
// chain slice's fixture app txstatus, and go-chaintracks' own client (`client.New`, as the binary uses it) reading a stand-in
// chaintracks service over HTTP (testsupport/chaintest Tracks). Every header is made here (chaintest);
// the host takes headers ONLY through the follower.
//
// SKEIN_HEADERS_MEASURE=N (e.g. 100000) runs TestHeadersMeasure: N regtest headers filled from zero
// in pages of headers.DefaultPage on a home under /var/tmp; time and store bytes per header.

import (
	"context"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	ctclient "github.com/bsv-blockchain/go-chaintracks/client"
	"github.com/bsv-blockchain/go-sdk/block"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/headers"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// follow: a follower over tracks for e's host (pages of page; interval iv), started.
func (e *env) follow(tracks *chaintest.Tracks, page uint32, iv time.Duration) *headers.Follower {
	e.t.Helper()
	f, err := headers.New(headers.Config{Chain: e.h.Chain(), Source: ctclient.New(tracks.URL()), Page: page, Interval: iv, Log: quiet})
	if err != nil {
		e.t.Fatal(err)
	}
	f.Start(context.Background())
	e.t.Cleanup(f.Close)
	return f
}

// level: waits until the holder's tip is tracks' tip (within d).
func (e *env) level(tracks *chaintest.Tracks, d time.Duration) {
	e.t.Helper()
	want := tracks.TipHeader()
	end := time.Now().Add(d)
	for {
		tip := e.h.Chain().Tip()
		if tip.Hash == want.Hash && tip.Height == want.Height {
			return
		}
		if time.Now().After(end) {
			e.t.Fatalf("the holder's tip %d %s, the source's %d %s", tip.Height, tip.Hash, want.Height, want.Hash)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// put: the chain builder's last header into tracks.
func (e *env) put(tracks *chaintest.Tracks, raw []byte) { tracks.Put(e.c.Height(), raw) }

// TestHeaderFollower: the follower and the chain service alone, no instance: a home fills from zero;
// a tip event is followed; a tip whose event is lost is caught by the interval; a heavier branch from
// below our tip is taken; a stop and a start resumes from the chain's tip (only the new headers asked
// for and taken).
func TestHeaderFollower(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{app: tsApp, chain: true})
		tracks := chaintest.NewTracks(t)

		// 1. From zero: 40 empty blocks, pages of 16 (three runs).
		for i := 0; i < 40; i++ {
			e.put(tracks, e.c.Empty())
		}
		f, err := headers.New(headers.Config{Chain: e.h.Chain(), Source: ctclient.New(tracks.URL()), Page: 16, Log: quiet})
		if err != nil {
			t.Fatal(err)
		}
		res, err := f.Fill(context.Background())
		if err != nil || res.Taken != 40 || res.Runs != 3 || res.Tip.Height != 40 || res.Tip.Hash != tracks.TipHeader().Hash {
			t.Fatalf("the fill from zero: %+v %v", res, err)
		}
		select {
		case <-f.CaughtUp():
		default:
			t.Fatal("CaughtUp not closed after a fill that reached the source's tip")
		}

		// 2. Started: two blocks, each announced by a tip event.
		f = e.follow(tracks, 16, time.Hour)
		for i := 0; i < 2; i++ {
			e.put(tracks, e.c.Empty())
			tracks.Notify()
			e.level(tracks, 30*time.Second)
		}
		forkAt := e.c.Height()

		// 3. A tip whose event is lost (no Notify): the interval's fill takes it.
		f.Close()
		f = e.follow(tracks, 16, 100*time.Millisecond)
		e.put(tracks, e.c.Empty())
		e.level(tracks, 30*time.Second)

		// 4. A reorg: a heavier branch from below block forkAt (three empty blocks against our two),
		// announced as a reorg; the chain takes it.
		e.c.Fork(forkAt - 1)
		for i := 0; i < 3; i++ {
			e.put(tracks, e.c.Empty())
		}
		tracks.NotifyReorg(forkAt-1, 2)
		e.level(tracks, 30*time.Second)

		// 5. A stop and a start: the chain's tip stands; a fill asks only for what is new.
		f.Close()
		e.stop()
		e.start()
		e.level(tracks, time.Second)
		for i := 0; i < 5; i++ {
			e.put(tracks, e.c.Empty())
		}
		f2, _ := headers.New(headers.Config{Chain: e.h.Chain(), Source: ctclient.New(tracks.URL()), Page: 16, Log: quiet})
		gets := tracks.Gets()
		res, err = f2.Fill(context.Background())
		if err != nil || res.Taken != 5 || res.Runs != 1 || tracks.Gets() != gets+1 {
			t.Fatalf("after a restart: %+v %v (gets %d → %d)", res, err, gets, tracks.Gets())
		}
		e.level(tracks, time.Second)
	})
}

// TestHeaderFollowerWatcher: the same follower with an instance of the fixture app holding a
// transaction submitted with its proof: when a heavier branch from below its block comes, its proof no
// longer stands (nothing written about it), the chain-status service hands the instance the header now at that height, and
// the instance's chain app states its chain/proof zeros; the transaction stays (chain/tx untouched:
// it arrived proven and waits for the chain to prove it again).
func TestHeaderFollowerWatcher(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{app: tsApp, chain: true})
		e.overlays("ts")
		tracks := chaintest.NewTracks(t)

		// 1. From zero: 40 empty blocks, pages of 16 (three runs), before any instance needs them.
		for i := 0; i < 40; i++ {
			e.put(tracks, e.c.Empty())
		}
		f, err := headers.New(headers.Config{Chain: e.h.Chain(), Source: ctclient.New(tracks.URL()), Page: 16, Log: quiet})
		if err != nil {
			t.Fatal(err)
		}
		res, err := f.Fill(context.Background())
		if err != nil || res.Taken != 40 || res.Runs != 3 || res.Tip.Height != 40 || res.Tip.Hash != tracks.TipHeader().Hash {
			t.Fatalf("the fill from zero: %+v %v", res, err)
		}
		select {
		case <-f.CaughtUp():
		default:
			t.Fatal("CaughtUp not closed after a fill that reached the source's tip")
		}

		// 2. Started: a funding and a transaction mined, each announced by a tip event; the transaction
		// submitted (its BEEF proven): the chain proves it, the instance follows it.
		f = e.follow(tracks, 16, time.Hour)
		fund := e.c.Fund(2)
		e.put(tracks, e.mine(fund))
		tracks.Notify()
		e.level(tracks, 30*time.Second)
		tok := e.plain(fund, 0)
		e.put(tracks, e.mine(tok))
		tracks.Notify()
		e.level(tracks, 30*time.Second)
		tokHeight := e.c.Height()
		e.send(tok)
		e.waitProven(tok, uint64(tokHeight))
		eventually(t, time.Minute, "ts holds tok proven", func() bool { return e.recordedAs(tok) == proven })

		// 3. A tip whose event is lost (no Notify): the interval's fill takes it.
		f.Close()
		f = e.follow(tracks, 16, 100*time.Millisecond)
		e.put(tracks, e.c.Empty())
		e.level(tracks, 30*time.Second)

		// 4. A reorg: a heavier branch from below the token's block (three empty blocks against our
		// two), announced as a reorg; the chain takes it; the transaction is no longer proven there (its
		// one proof stored, its root not our header's now) and the instance, handed the header now at that height, zeroes its proof;
		// the transaction stays.
		e.c.Fork(tokHeight - 1)
		for i := 0; i < 3; i++ {
			e.put(tracks, e.c.Empty())
		}
		tracks.NotifyReorg(tokHeight-1, 2)
		e.level(tracks, 30*time.Second)
		if p, _, n := e.proof(tok); p || n != 1 || !e.held(tok) {
			t.Fatalf("the reorg: proven %v, %d versions of the proof fact, held %v", p, n, e.held(tok))
		}
		e.waitRecorded(tok, unprovenAgain)

		// 5. A stop and a start: the holder's tip stands; a fill asks only for what is new.
		f.Close()
		e.stop()
		e.start()
		e.level(tracks, time.Second)
		for i := 0; i < 5; i++ {
			e.put(tracks, e.c.Empty())
		}
		f2, _ := headers.New(headers.Config{Chain: e.h.Chain(), Source: ctclient.New(tracks.URL()), Page: 16, Log: quiet})
		gets := tracks.Gets()
		res, err = f2.Fill(context.Background())
		if err != nil || res.Taken != 5 || res.Runs != 1 || tracks.Gets() != gets+1 {
			t.Fatalf("after a restart: %+v %v (gets %d → %d)", res, err, gets, tracks.Gets())
		}
		e.level(tracks, time.Second)
	})
}

// TestHeaderFollowerOtherChain: a source whose chain does not link to this home's genesis (another
// network's): no run connects, ErrNoConnection, nothing taken, CaughtUp stays open.
func TestHeaderFollowerOtherChain(t *testing.T) {
	b := enginetest.Backends()[0]
	e := newEnv(t, b, opts{app: tsApp, chain: true})
	tracks := chaintest.NewTracks(t)
	// A header at height 1 that meets the regtest target but whose parent is not the genesis.
	h := block.Header{Version: 1, Timestamp: 1296688602, Bits: 0x207fffff}
	h.PrevHash[0] = 1
	limit := new(big.Int).Lsh(big.NewInt(0x7fffff), 8*(0x20-3))
	for {
		hash := h.Hash()
		if n, _ := new(big.Int).SetString(hash.String(), 16); n.Cmp(limit) <= 0 {
			break
		}
		h.Nonce++
	}
	tracks.Put(1, h.Bytes())
	f, _ := headers.New(headers.Config{Chain: e.h.Chain(), Source: ctclient.New(tracks.URL()), Page: 16, Log: quiet})
	res, err := f.Fill(context.Background())
	if !errors.Is(err, headers.ErrNoConnection) || res.Taken != 0 {
		t.Fatalf("an unlinked chain: %+v %v", res, err)
	}
	t.Logf("refused: %v", err)
	select {
	case <-f.CaughtUp():
		t.Fatal("CaughtUp closed by a failed fill")
	default:
	}
}

// TestHeadersMeasure: SKEIN_HEADERS_MEASURE=N regtest headers (empty blocks) filled from zero into a
// fresh home under /var/tmp, pages of headers.DefaultPage, through the same client and follower the
// binary runs; time, runs, store bytes per header (the home's store/ before and after). Reported,
// not gated.
func TestHeadersMeasure(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("SKEIN_HEADERS_MEASURE"))
	if n <= 0 {
		t.Skip("SKEIN_HEADERS_MEASURE=N (headers) runs this measurement")
	}
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{disk: true, app: tsApp, chain: true})
		tracks := chaintest.NewTracks(t)
		made := time.Now()
		for i := 0; i < n; i++ {
			e.put(tracks, e.c.Empty())
		}
		t.Logf("%d regtest headers made in %v", n, time.Since(made).Round(time.Millisecond))
		before := dirBytes(t, filepath.Join(e.cfg.Home, "store"))
		f, err := headers.New(headers.Config{Chain: e.h.Chain(), Source: ctclient.New(tracks.URL()), Log: quiet})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		res, err := f.Fill(context.Background())
		took := time.Since(start)
		if err != nil || res.Tip.Height != uint32(n) {
			t.Fatalf("the fill: %+v %v", res, err)
		}
		e.stop() // the store's files settled (Pebble flushed and closed)
		after := dirBytes(t, filepath.Join(e.cfg.Home, "store"))
		per := float64(after-before) / float64(n)
		t.Logf("MEASURE %s: %d headers, %d runs of %d, %v (%.0f headers/s, %.3f ms per run); store %d → %d bytes, %.0f bytes per header",
			b.Name, n, res.Runs, headers.DefaultPage, took.Round(time.Millisecond), float64(n)/took.Seconds(),
			float64(took.Milliseconds())/float64(res.Runs), before, after, per)
	})
}

// dirBytes: the bytes of every regular file under dir.
func dirBytes(t testing.TB, dir string) int64 {
	t.Helper()
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			n += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}
