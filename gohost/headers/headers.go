// Package headers is the host's header follower (agent-env plans/opns-overlay/plan-real-chain.md
// 2b, 2e): it keeps the chain service's headers (the "holder" below) level with a chaintracks
// service, so the chain can check a merkle proof at any height.
//
// The source is trusted for nothing. It supplies raw 80-byte headers; the chain service checks each
// one (its target, its work, its link back to the network's genesis) and takes the heavier branch
// (gohost/chain TakeHeaders). The follower only decides WHICH headers to
// offer: from the holder's tip on, in pages, parents first; when a page does not connect
// (chain.ErrUnconnected: the source's chain forked below our tip) it offers runs that start lower,
// doubling the step back, so a competing branch reaches the holder from below the fork and the
// holder's heavier-branch rule decides. It never asks the source to judge anything (no
// IsValidRootForHeight).
//
// The source is go-chaintracks' `chaintracks.Chaintracks` interface, used as it is: its remote client
// (`client.New(url)`, against a chaintracks service such as Arcade's `/chaintracks`) today, its
// embedded chain manager later. The client's tip and reorg streams drop events by design (buffer 1,
// non-blocking sends), so a tip or a reorg event is only a WAKE-UP: every wake-up, and every
// Interval, the follower fills from the holder's own tip to the source's tip.
package headers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-chaintracks/chaintracks"
	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/chain"
)

// Defaults.
const (
	// DefaultPage: headers per GetHeaders call and per TakeHeaders run (one chain write
	// each); the released host's page (2016, one difficulty period).
	DefaultPage = 2016
	// DefaultInterval: the fill without a wake-up.
	DefaultInterval = 60 * time.Second
	// DefaultMaxBack: how far below the holder's tip a run may start when looking for the fork, in
	// pages (the released host stepped back up to 8 pages).
	DefaultMaxBack = 8
)

// ErrNoConnection: the source's chain does not connect to the holder's even at the furthest step
// back (or at height 1: another network's chain, whose first header does not link to this network's
// genesis).
var ErrNoConnection = errors.New("headers: the source's chain does not connect to this home's chain")

// Config of a Follower. Chain and Source are required.
type Config struct {
	Chain  *chain.Service          // the host's chain service (Host.Chain())
	Source chaintracks.Chaintracks // e.g. go-chaintracks client.New(url)
	// Page: DefaultPage when 0. Interval: DefaultInterval when 0. MaxBack: DefaultMaxBack when 0.
	Page     uint32
	Interval time.Duration
	MaxBack  int
	Log      *slog.Logger // nil → slog.Default()
}

// Follower: see the package comment. Safe for concurrent use.
type Follower struct {
	c   Config
	log *slog.Logger

	fill sync.Mutex // one fill at a time

	mu       sync.Mutex
	tip      chain.Tip     // the holder's tip after the last fill
	caught   chan struct{} // closed by the first fill that reached the source's tip
	isCaught bool

	cancel context.CancelFunc
	done   chan struct{}
}

// New: a Follower over c, not running (Start runs it; Fill fills once).
func New(c Config) (*Follower, error) {
	if c.Chain == nil || c.Source == nil {
		return nil, errors.New("headers: Config.Chain and Config.Source are required")
	}
	if c.Page == 0 {
		c.Page = DefaultPage
	}
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.MaxBack <= 0 {
		c.MaxBack = DefaultMaxBack
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	return &Follower{c: c, log: log, caught: make(chan struct{})}, nil
}

// Result: what one Fill did.
type Result struct {
	Tip      chain.Tip // the holder's tip after it
	Target   uint32    // the source's tip height as its client reported it (a hint; 0: none)
	Taken    int       // headers handed to the holder (known ones included)
	Runs     int       // TakeHeaders calls
	StepBack int       // runs that did not connect and were offered again from lower down
}

// Fill: one fill, now: from the holder's tip up, until the source has no more headers above it.
func (f *Follower) Fill(ctx context.Context) (Result, error) {
	f.fill.Lock()
	defer f.fill.Unlock()
	res, err := f.fillOnce(ctx)
	f.mu.Lock()
	if !res.Tip.Hash.IsEqual(&chainhash.Hash{}) || err == nil {
		f.tip = res.Tip
	}
	if err == nil && !f.isCaught {
		f.isCaught = true
		close(f.caught)
	}
	f.mu.Unlock()
	return res, err
}

func (f *Follower) fillOnce(ctx context.Context) (Result, error) {
	var res Result
	tip, err := f.c.Chain.Tip(ctx)
	if err != nil {
		return res, err
	}
	res.Tip = tip
	// The source's tip: a hint only (the client answers its stream's last tip while subscribed).
	// The fill asks for headers above the holder's tip until the source has none.
	target := f.c.Source.GetTip(ctx)
	if target != nil {
		res.Target = target.Height
	}
	back := 0 // pages below the holder's tip the run being offered starts (0: just above it)
	from := tip.Height + 1
	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		// A run from below the holder's tip reaches one page above it, so the competing branch is
		// offered whole (the holder weighs the run it is given against ours from the fork).
		count := f.c.Page * uint32(back+1)
		hs, err := f.c.Source.GetHeaders(ctx, from, count)
		if err != nil {
			return res, fmt.Errorf("headers: GetHeaders(%d, %d): %w", from, count, err)
		}
		if len(hs) == 0 {
			if back == 0 && target != nil && target.Header != nil && target.Height == res.Tip.Height && !target.Hash.IsEqual(&res.Tip.Hash) {
				// Nothing above our tip, and the source's tip at our height is another header:
				// offer its branch from below (the holder takes it only if heavier).
				back, from, err = f.stepBack(&res, back)
				if err != nil {
					return res, err
				}
				continue
			}
			return res, nil // the source has nothing above the holder's tip
		}
		raws := make([][]byte, 0, len(hs))
		for _, h := range hs {
			if h == nil || h.Header == nil {
				return res, errors.New("headers: the source answered an empty header")
			}
			raws = append(raws, h.Header.Bytes())
		}
		got, err := f.c.Chain.TakeHeaders(ctx, from, raws)
		res.Runs++
		if errors.Is(err, chain.ErrUnconnected) {
			// The run's first parent is not on our best chain: the source forked below it. Offer
			// a run from lower down.
			if back, from, err = f.stepBack(&res, back); err != nil {
				return res, err
			}
			continue
		}
		if err != nil {
			return res, err
		}
		res.Taken += len(raws)
		if res.Tip, err = f.c.Chain.Tip(ctx); err != nil {
			return res, err
		}
		if back > 0 && got.Added+got.Replaced == 0 {
			// A run from below the fork that the holder did not take as heavier: our branch
			// stands; the source's branch must carry more work first.
			return res, nil
		}
		back = 0
		from = res.Tip.Height + 1
		if len(hs) < int(count) {
			return res, nil // a short page: the source has no more now
		}
	}
}

// stepBack: the next start below the holder's tip for a run that must reach below the fork: 1, 2,
// 4 … pages below, at most MaxBack pages, never below height 1.
func (f *Follower) stepBack(res *Result, back int) (int, uint32, error) {
	res.StepBack++
	if res.Tip.Height < 1 || back > 0 && back*int(f.c.Page) >= int(res.Tip.Height) {
		return back, 0, fmt.Errorf("%w (at height 1: another network's chain?)", ErrNoConnection)
	}
	if back == 0 {
		back = 1
	} else {
		back *= 2
	}
	if back > f.c.MaxBack {
		return back, 0, fmt.Errorf("%w (%d pages below the holder's tip %d %s)", ErrNoConnection, f.c.MaxBack, res.Tip.Height, res.Tip.Hash)
	}
	from := uint32(1)
	if step := int64(back) * int64(f.c.Page); int64(res.Tip.Height) > step {
		from = uint32(int64(res.Tip.Height) - step + 1)
	}
	return back, from, nil
}

// Start: the follower runs until Close: one fill now, then one on every tip or reorg event of the
// source and every Interval. A failed fill is logged and tried again at the next wake-up.
func (f *Follower) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	f.cancel = cancel
	f.done = make(chan struct{})
	tips := f.c.Source.Subscribe(ctx)
	reorgs := f.c.Source.SubscribeReorg(ctx)
	go func() {
		defer close(f.done)
		t := time.NewTicker(f.c.Interval)
		defer t.Stop()
		for {
			f.logFill(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case _, ok := <-tips:
				if !ok {
					tips = nil
				}
			case _, ok := <-reorgs:
				if !ok {
					reorgs = nil
				}
			}
		}
	}()
}

func (f *Follower) logFill(ctx context.Context) {
	start := time.Now()
	res, err := f.Fill(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		f.log.Warn("headers: a fill failed; trying again at the next tip or interval", "error", err, "tip", res.Tip.Height, "target", res.Target)
		return
	}
	if res.Taken > 0 || res.StepBack > 0 {
		f.log.Info("headers: filled", "tip", res.Tip.Height, "hash", res.Tip.Hash, "taken", res.Taken, "runs", res.Runs, "stepBack", res.StepBack, "took", time.Since(start).Round(time.Millisecond))
	}
}

// Close: stops a started follower and waits for its fill to end.
func (f *Follower) Close() {
	if f.cancel == nil {
		return
	}
	f.cancel()
	<-f.done
}

// Tip: the holder's tip after the last fill.
func (f *Follower) Tip() chain.Tip {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tip
}

// CaughtUp: closed once a fill has reached the source's tip (the holder then holds every header the
// source had at that moment).
func (f *Follower) CaughtUp() <-chan struct{} { return f.caught }

// WaitCaughtUp: blocks until CaughtUp, or ctx is done.
func (f *Follower) WaitCaughtUp(ctx context.Context) error {
	select {
	case <-f.caught:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
