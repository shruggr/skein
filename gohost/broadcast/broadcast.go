// Package broadcast is the host's service that gets every transaction the chain holds unproven
// PROVEN (plans/skein-next/plan-host-network.md A, step N1; the owner, 2026-12-03: "The hosts job is
// to get unproven transactions proven"). It is a host-side service beside the front, as the onboard
// certifier is: it decides nothing about a transaction. It is a durable service of the host's tool
// (Service, given to host.Config.Services). Four parts, one Service:
//
//   - the QUEUE (queue.go): told every save of an instance's follow fact `chain/tx/<txid>` not zero,
//     the transaction and each unproven ancestor the chain holds get a row (in memory and in the
//     service's own list in host records); told a save of the chain's that makes the transaction
//     proven (a proof given, or the header its proof's root is: chain.Service.ProvenBy), the row
//     settles; a rejection the `chain` instance's intake took (200) settles it too. At
//     Start the list is read; a row's `since` is when it was told or read in this run.
//   - the SENDER posts each queued transaction through go-sdk's transaction.Broadcaster (the setting;
//     go-sdk's broadcaster.Arc first), in Extended Format built from the chain's own transactions
//     (chain.Service.Tx), a row waiting while a parent of it is still queued and not taken. A failed
//     post is retried with back-off; it is never a rejection.
//   - the INTAKE takes one status at a time (Take: txid, status word, optional merkle path): a path
//     (MINED / IMMUTABLE) is offered to the chain as a proof (chain.Service.OfferProof); a rejection
//     word (REJECTED, INVALID, MALFORMED) a signed request to the `chain` instance's intake, with the
//     broadcaster's own key (host.Host.Reject: POST /chain/reject). Arcade's stream (arcadeclient Subscribe, then GetStatus for a
//     terminal status) feeds it now; web callbacks can feed the same Take later.
//   - the RECONCILE asks the status of every queued transaction (arcadeclient GetStatus) at start and
//     periodically, so a status the stream lost is taken, and a transaction Arcade never got is posted
//     again.
//
// A product waits on the outcome of this host's broadcast of a transaction (taken, or refused as
// invalid) with WaitTaken (taken.go).
//
// Stored: the unsettled transactions (the list) and the service's progress (gohost/tell). The retry
// state, taken and the waits are in memory, rebuilt from the list and the start's reconcile.
package broadcast

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/b-open-io/1sat-stack/pkg/arcadeclient"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/tell"
)

// Defaults.
const (
	DefaultRetry        = time.Second
	DefaultMaxRetry     = 5 * time.Minute
	DefaultGiveUp       = 24 * time.Hour
	DefaultTick         = 5 * time.Second
	DefaultReconcile    = 10 * time.Minute
	DefaultReconcileAge = 5 * time.Minute
)

// StatusSource: a transaction's status by txid (arcadeclient.Client.GetStatus: nil, nil when the
// broadcaster has no record of it).
type StatusSource interface {
	GetStatus(ctx context.Context, txid string) (*arcadeclient.TransactionStatus, error)
}

// EventSource: the broadcaster's status stream (arcadeclient.Client.Subscribe).
type EventSource interface {
	Subscribe(ctx context.Context, lastEventID string) <-chan *arcadeclient.SSEEvent
}

// Config of a Service. Broadcaster and Status are required.
type Config struct {
	// Broadcaster: go-sdk's transaction.Broadcaster the queue posts through (go-sdk's broadcaster.Arc).
	Broadcaster transaction.Broadcaster
	// Status: a transaction's status (Arcade's GET /tx/<txid>, arcadeclient).
	Status StatusSource
	// Events: the status stream (Arcade's /events, arcadeclient); nil: none (the reconcile only).
	Events EventSource

	Retry        time.Duration // the first back-off after a failed post; 0 → DefaultRetry
	MaxRetry     time.Duration // the longest back-off; 0 → DefaultMaxRetry
	GiveUp       time.Duration // a row stops being posted this long after it was queued in this run (until a reconcile finds it untaken); 0 → DefaultGiveUp
	Tick         time.Duration // how often the reconcile's time is looked at; 0 → DefaultTick
	Reconcile    time.Duration // how often queued rows are asked for; 0 → DefaultReconcile
	ReconcileAge time.Duration // a periodic reconcile asks for rows queued at least this long; 0 → DefaultReconcileAge
	Log          *slog.Logger  // nil → slog.Default()
}

// item: one queued transaction (a row), in memory.
type item struct {
	txid     string
	since    time.Time // when it was told or read from the list in this run
	taken    bool      // the broadcaster has it (a post answered success, or it reported a status)
	attempts int
	next     time.Time     // a failed post's next try
	givenUp  bool          // not posted again until a reconcile finds it untaken
	outcome  *Taken        // this host's broadcast of it taken or refused (taken.go), once known
	posting  chan struct{} // non-nil while a post of it is in flight; closed when that post has answered
	posts    int           // posts of it begun in this process
}

// Service: see the package comment. Safe for concurrent use.
type Service struct {
	c   Config
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	sendWake chan struct{}

	mu     sync.Mutex
	h      *host.Host
	closed bool
	items  map[string]*item
	order  []string                     // queued txids in the order told (parents first inside one save)
	holds  map[string]map[hold]struct{} // the waits on a txid's outcome (taken.go)
	early  []*tell.Work                 // told before Start: taken at Start

	// Test hooks (nil in use).
	onPost   func(txid string, ok bool, code string)
	onReject func(txid string, rejected bool, err error)
}

// New: a Service that sends nothing until Start; give its Service to host.Config.Services before
// host.Start. What it is told before Start is kept and acted on at Start.
func New(c Config) (*Service, error) {
	if c.Broadcaster == nil || c.Status == nil {
		return nil, errors.New("broadcast: Config.Broadcaster and Config.Status are required")
	}
	if c.Retry <= 0 {
		c.Retry = DefaultRetry
	}
	if c.MaxRetry <= 0 {
		c.MaxRetry = DefaultMaxRetry
	}
	if c.GiveUp <= 0 {
		c.GiveUp = DefaultGiveUp
	}
	if c.Tick <= 0 {
		c.Tick = DefaultTick
	}
	if c.Reconcile <= 0 {
		c.Reconcile = DefaultReconcile
	}
	if c.ReconcileAge <= 0 {
		c.ReconcileAge = DefaultReconcileAge
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{c: c, log: log, ctx: ctx, cancel: cancel,
		sendWake: make(chan struct{}, 1), items: map[string]*item{}}, nil
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Start: the service over h (started, with this Service among its services): its list read (each
// row in memory), then the loops — the sender, the stream, the tick (the periodic reconcile) — and one
// reconcile of every row. A row queued before the loops (the list, and what was told during the
// host's start) is not posted until that reconcile has asked for it: the broadcaster may have it
// already (then it is not sent twice), or not (then it is posted).
func (s *Service) Start(h *host.Host) error {
	if h == nil {
		return errors.New("broadcast: no host")
	}
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return errors.New("broadcast: closed")
	case s.h != nil:
		s.mu.Unlock()
		return errors.New("broadcast: started already")
	}
	s.h = h
	n := 0
	err := h.Tool().List(Name).Scan(func(k, _ []byte) error {
		n++
		s.addLocked(string(k), time.Now())
		return nil
	})
	if err != nil {
		s.h = nil
		s.mu.Unlock()
		return fmt.Errorf("broadcast: its list of unsettled transactions: %w", err)
	}
	defer s.mu.Unlock()
	for _, it := range s.items {
		it.taken = true // asked by the start's reconcile first
	}
	early := s.early
	s.early = nil
	s.log.Info("broadcast: started", "queued", len(s.items), "listed", n, "told", len(early))
	if len(early) > 0 {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for _, w := range early {
				s.takeDone(w)
			}
		}()
	}
	s.wg.Add(2)
	go s.sendLoop()
	go s.tickLoop()
	if s.c.Events != nil {
		s.wg.Add(1)
		go s.streamLoop()
	}
	wake(s.sendWake)
	return nil
}

// Close: every loop stopped and waited for (no Front call after it returns). Call it before
// Front().Stopping(), the HTTP server's shutdown and Host.Stop.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
}

// Queued: the txids queued now (tests, diagnostics).
func (s *Service) Queued() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.items))
	for _, t := range s.order {
		if s.items[t] != nil {
			out = append(out, t)
		}
	}
	return out
}
