// Package broadcast is the host's service that gets every transaction the install's node holds
// unproven PROVEN (plans/skein-next/plan-host-network.md A, step N1; the owner, 2026-12-03: "The
// hosts job is to get unproven transactions proven"). It is a host-side service beside the front, as
// the onboard certifier is: it decides nothing about a transaction. Four parts, one Service:
//
//   - the FOLLOWER reads the node's status facts `chain/tx/<txid>` (one at intake, one at each change;
//     skein-chain src/main.zig) from its own durable marker, in log order: a transaction whose latest
//     fact is `pending` or `seen` (unproven) gets a queue row; `mined` or `rejected` removes it. The
//     node's `broadcast` emit (chain.Broadcaster, the host's Config.Broadcaster) is only a nudge that
//     wakes it; a stop between the node's save and the nudge loses nothing (the next start reads on
//     from the marker).
//   - the SENDER posts each queued transaction through go-sdk's transaction.Broadcaster (the setting;
//     go-sdk's broadcaster.Arc first), in Extended Format built from the node's own blocks, a row
//     waiting while a parent of it is still queued and not taken. A failed post is retried with
//     back-off; it is never a rejection.
//   - the INTAKE takes one status at a time (Take: txid, status word, optional merkle path): a path
//     (MINED / IMMUTABLE) is offered to the node as a proof (chain.Service.OfferProof; one before its
//     header is kept in memory and offered again when the header holder's tip reaches its height); a
//     rejection word (REJECTED, INVALID, MALFORMED: the chain app's) becomes a SIGNED attestation by the
//     host's status key at the node's /chain/rejected, handed in through Front.ServeRecord — the kernel
//     checks the signature and the role `chain.status`. Arcade's stream (arcadeclient Subscribe, then
//     GetStatus for a terminal status) feeds it now; web callbacks can feed the same Take later.
//   - the RECONCILE asks the status of every queued transaction (arcadeclient GetStatus) at start and
//     periodically, so a status the stream lost is taken, and a transaction Arcade never got is posted
//     again.
//
// Stored (host records): 'q' ‖ txid hex → dag-cbor {since: ms} per queued transaction; 't' ‖
// "chain/tx/" → the follower's marker (the place {s, i, thread} of the last fact read). Everything
// else (retry state, taken, early proofs) is in memory and rebuilt by the start's reconcile.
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
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/host"
)

// Defaults.
const (
	DefaultRetry        = time.Second
	DefaultMaxRetry     = 5 * time.Minute
	DefaultGiveUp       = 24 * time.Hour
	DefaultTick         = 5 * time.Second
	DefaultReconcile    = 10 * time.Minute
	DefaultReconcileAge = 5 * time.Minute
	DefaultPage         = 500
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
	GiveUp       time.Duration // a row stops being posted this long after it was queued (until the next start or reconcile finds it untaken); 0 → DefaultGiveUp
	Tick         time.Duration // how often the tip is looked at and the follower woken; 0 → DefaultTick
	Reconcile    time.Duration // how often queued rows are asked for; 0 → DefaultReconcile
	ReconcileAge time.Duration // a periodic reconcile asks for rows queued at least this long; 0 → DefaultReconcileAge
	Page         int           // facts read per events page; 0 → DefaultPage
	Log          *slog.Logger  // nil → slog.Default()
}

// item: one queued transaction (a row), in memory.
type item struct {
	txid     string
	since    time.Time // when it was queued (the row's)
	taken    bool      // the broadcaster has it (a post answered success, or it reported a status)
	attempts int
	next     time.Time // a failed post's next try
	givenUp  bool      // not posted again until a reconcile finds it untaken
}

// early: a proof the node refused as early (no header at its height yet).
type early struct {
	path   []byte
	height uint64 // 0: not known (offered at every tick)
}

// Service: see the package comment. Safe for concurrent use.
type Service struct {
	c   Config
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	followWake chan struct{}
	sendWake   chan struct{}
	fmu        sync.Mutex // one read of the facts at a time

	mu      sync.Mutex
	h       *host.Host
	status  *wallet.CompletedProtoWallet // the host's status key
	closed  bool
	items   map[string]*item
	order   []string // queued txids in the order the follower queued them (parents first)
	early   map[string]early
	marker  *chain.Place
	lastTip string

	// Test hooks (nil in use).
	onPost   func(txid string, ok bool, code string)
	onAttest func(txid string, status int, code string)
}

// New: a Service that does nothing until Start; it is the host's chain.Broadcaster (give it to
// host.Config.Broadcaster before host.Start). A nudge before Start is kept and acted on at Start.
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
	if c.Page <= 0 {
		c.Page = DefaultPage
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{c: c, log: log, ctx: ctx, cancel: cancel,
		followWake: make(chan struct{}, 1), sendWake: make(chan struct{}, 1),
		items: map[string]*item{}, early: map[string]early{}}, nil
}

// Broadcast: chain.Broadcaster — the node recorded a transaction unproven. A nudge only: the
// follower reads the node's facts (the transaction's `pending` among them). Never blocks.
func (s *Service) Broadcast(chain.Broadcast) error {
	wake(s.followWake)
	return nil
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Start: the service over h (started, with its chain node): the queue's rows and the follower's
// marker read, then the loops — the follower (from the marker), the sender, the stream, the tick
// (tip, early proofs, the periodic reconcile) — and one reconcile of every row once the first read of
// the facts is done.
func (s *Service) Start(h *host.Host) error {
	if h == nil || h.Chain() == nil {
		return errors.New("broadcast: the host runs no chain node (nothing to prove)")
	}
	w, err := wallet.NewCompletedProtoWallet(h.StatusKey())
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("broadcast: closed")
	}
	if s.h != nil {
		return errors.New("broadcast: started already")
	}
	s.h, s.status = h, w
	if err := s.loadLocked(); err != nil {
		s.h = nil
		return fmt.Errorf("broadcast: reading the queue: %w", err)
	}
	s.log.Info("broadcast: started", "queued", len(s.items), "node", h.Chain().Node())
	s.wg.Add(3)
	go s.followLoop()
	go s.sendLoop()
	go s.tickLoop()
	if s.c.Events != nil {
		s.wg.Add(1)
		go s.streamLoop()
	}
	wake(s.followWake)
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

// Early: the txids whose proof waits for its header (tests, diagnostics).
func (s *Service) Early() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.early))
	for t := range s.early {
		out = append(out, t)
	}
	return out
}
