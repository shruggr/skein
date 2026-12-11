// Package status is the host's CHAIN STATUS SERVICE (kernel-app section 6; plan-ka-chain.md 2.5): a
// durable service of the host's tool (gohost/tell), named `chain-status`, that delivers a followed
// transaction's status to every instance following it.
//
// FOLLOWING: an instance follows a transaction by its follow fact `kernel/chain/tx/<txid hex>`
// (store.ChainTxPrefix), stated by the kernel alone — by the step that carries the chain's half for
// the transaction (a route's `kernel.beef` check), and by each status it takes. The store keeps a name
// key for every such fact of a set (store.Named, store.Engine.Holders): who follows a transaction.
// (A package of its own, beside gohost/chain: it drives instances through the pool, which the chain
// package's own users' tests import.)
//
// TOLD A SAVE, the service works each of its facts:
//   - the chain's `chain/tx/<txid>`: each follower of the transaction gets a DELIVERY of the
//     transaction's status;
//   - the chain's `chain/output/<txid>.<vout>`: each follower gets a delivery of that output's status;
//   - an instance's follow fact with no `last` (the first, stated by the step that carried the half):
//     one delivery of the transaction's status to that instance, so a transaction already further
//     along than the half said is caught up (plan M-7). A status the instance took names its answer
//     (`last`): no delivery, no loop.
//
// A DELIVERY is the chain module's body for the transaction (or output) as the chain holds it NOW
// (chain.Service.StatusBody: its latest version, record and proof), handed to the follower as the
// arrival {answer: {from: "chain", name: "kernel/chain/tx/<txid hex>", body}, time} through its CHECK
// and COMMIT. The kernel checks every proof itself and takes a status only when it is newer than the
// one its fact holds (409 ERR_NOT_NEWER otherwise), so nothing the service says is trusted and a
// delivery too many costs one refused check. Taking the latest is enough: each version of the
// follow fact restates the transaction's whole status.
//
// EACH INSTANCE HAS ITS OWN QUEUE, and a told save is DONE when each delivery it asked for ended in a
// kernel answer or was kept for an instance that does not run, exactly as the delivery service's
// (gohost/follow): a host error is tried again after a back-off.
package status

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// Name: the service's name (its progress and records in the tool).
const Name = "chain-status"

// OutputPrefix: the chain's output facts, `chain/output/<txid>.<vout>`.
const OutputPrefix = chain.App + "/output/"

// Config of a Service. Pool, Store and Chain are required.
type Config struct {
	Pool  *pool.Pool
	Store store.Engine
	Chain *chain.Service
	// Log: nil → slog.Default().
	Log *slog.Logger
}

// job: one delivery to an instance: the transaction, and the output (out) or the transaction itself.
type job struct {
	txid chainhash.Hash
	vout uint32
	out  bool
}

type queue struct {
	order   []job
	works   map[job][]*tell.Work
	running bool
}

func (q *queue) idle() bool { return len(q.order) == 0 }

// Service: see the package comment. Safe for concurrent use.
type Service struct {
	c   Config
	log *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	queues map[string]*queue
	owed   map[*tell.Work]int

	// Test hook (nil in use): after each delivery, its outcome code ("" taken).
	onDeliver func(handle string, txid chainhash.Hash, vout *uint32, code string, err error)
}

// New: a Service; its Service() is given to the host's tool.
func New(c Config) (*Service, error) {
	if c.Pool == nil || c.Store == nil || c.Chain == nil {
		return nil, errors.New("chain-status: Config.Pool, Config.Store and Config.Chain are required")
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{c: c, log: log, ctx: ctx, cancel: cancel, queues: map[string]*queue{}, owed: map[*tell.Work]int{}}, nil
}

// Service: the status service as the tool takes it: durable; the chain's transaction and output facts,
// and every instance's follow facts.
func (s *Service) Service() tell.Service {
	return tell.Service{Name: Name, Durable: true, Handle: s.told, Patterns: []tell.Pattern{
		{Chain: true, Prefix: chain.TxPrefix}, {Chain: true, Prefix: OutputPrefix}, {Prefix: store.ChainTxPrefix}}}
}

// Close: every queue's goroutine stopped and waited for. Call it before the tool's and the pool's
// Close. Deliveries not ended stay below the service's progress: the next start tells them again.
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

type target struct {
	handle string
	j      job
}

func (s *Service) told(w *tell.Work) {
	var ts []target
	for failures := 0; ; failures++ {
		var err error
		if ts, err = s.targets(w); err == nil {
			break
		}
		if s.ctx.Err() != nil {
			return
		}
		s.log.Warn("chain-status: reading a told save's followers; again later", "save", w.Number, "error", err)
		if tell.Pause(s.ctx, failures) != nil {
			return
		}
	}
	if len(ts) == 0 {
		w.Done()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	for _, t := range ts {
		s.queueLocked(t.handle, t.j, w)
	}
	for _, t := range ts {
		s.kickLocked(t.handle)
	}
}

func (s *Service) queueLocked(handle string, j job, w *tell.Work) {
	q := s.queues[handle]
	if q == nil {
		q = &queue{works: map[job][]*tell.Work{}}
		s.queues[handle] = q
	}
	ws, waiting := q.works[j]
	if !waiting {
		q.order = append(q.order, j)
	}
	for _, x := range ws {
		if x == w {
			return
		}
	}
	q.works[j] = append(ws, w)
	s.owed[w]++
}

func (s *Service) kickLocked(handle string) {
	q := s.queues[handle]
	if q == nil || q.running || q.idle() || s.closed {
		return
	}
	q.running = true
	s.wg.Add(1)
	go s.work(handle, q)
}

// targets: the deliveries w's facts ask for (the package comment); w.For set: those to that instance
// only.
func (s *Service) targets(w *tell.Work) ([]target, error) {
	var out []target
	seen := map[target]bool{}
	add := func(t target) {
		if !seen[t] && (w.For == "" || w.For == t.handle) {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, fa := range w.Facts {
		if !fa.Chain {
			txid, ok := followed(fa.Name)
			if !ok || (w.For != "" && w.For != fa.Source) {
				continue
			}
			rec, err := w.Record(fa)
			if err != nil {
				return nil, err
			}
			if _, took := rec["last"]; !took {
				add(target{fa.Source, job{txid: txid}})
			}
			continue
		}
		j, ok := subjectOf(fa.Name)
		if !ok {
			continue
		}
		hs, err := s.c.Store.Holders(FollowName(j.txid))
		if err != nil {
			return nil, err
		}
		for _, h := range hs {
			add(target{h, j})
		}
	}
	return out, nil
}

// FollowName: a transaction's follow fact, `kernel/chain/tx/<txid hex>`.
func FollowName(txid chainhash.Hash) string { return store.ChainTxPrefix + txid.String() }

// followed: the transaction a follow fact's name names.
func followed(name string) (chainhash.Hash, bool) {
	rest, ok := strings.CutPrefix(name, store.ChainTxPrefix)
	if !ok {
		return chainhash.Hash{}, false
	}
	h, err := chainhash.NewHashFromHex(rest)
	if err != nil {
		return chainhash.Hash{}, false
	}
	return *h, true
}

// subjectOf: the delivery a chain fact's name asks for: `chain/tx/<txid>` or `chain/output/<txid>.<vout>`.
func subjectOf(name string) (job, bool) {
	if rest, ok := strings.CutPrefix(name, chain.TxPrefix); ok {
		h, err := chainhash.NewHashFromHex(rest)
		if err != nil {
			return job{}, false
		}
		return job{txid: *h}, true
	}
	rest, ok := strings.CutPrefix(name, OutputPrefix)
	if !ok {
		return job{}, false
	}
	t, o, ok := strings.Cut(rest, ".")
	if !ok {
		return job{}, false
	}
	h, err := chainhash.NewHashFromHex(t)
	if err != nil {
		return job{}, false
	}
	n, err := strconv.ParseUint(o, 10, 32)
	if err != nil {
		return job{}, false
	}
	return job{txid: *h, vout: uint32(n), out: true}, true
}

func (s *Service) work(handle string, q *queue) {
	defer s.wg.Done()
	failures := 0
	for {
		if s.ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		if q.idle() {
			q.running = false
			if s.queues[handle] == q {
				delete(s.queues, handle)
			}
			s.mu.Unlock()
			return
		}
		order, works := q.order, q.works
		q.order, q.works = nil, map[job][]*tell.Work{}
		s.mu.Unlock()
		if s.pass(handle, order, works) {
			failures = 0
			continue
		}
		if tell.Pause(s.ctx, failures) != nil {
			return
		}
		failures++
	}
}

func (s *Service) pass(handle string, order []job, works map[job][]*tell.Work) bool {
	ok := true
	for _, j := range order {
		if s.ctx.Err() != nil {
			return true
		}
		ws := works[j]
		code, err := s.deliver(handle, j)
		if s.onDeliver != nil {
			var vout *uint32
			if j.out {
				vout = &j.vout
			}
			s.onDeliver(handle, j.txid, vout, code, err)
		}
		if errors.Is(err, pool.ErrStopped) {
			if s.skip(handle, ws) {
				s.ended(ws)
				continue
			}
		} else if err == nil {
			s.ended(ws)
			continue
		} else if s.ctx.Err() == nil {
			s.log.Warn("chain-status: a delivery not ended; again later", "instance", handle, "txid", j.txid.String(), "error", err)
		}
		s.mu.Lock()
		q := s.queues[handle]
		if _, waiting := q.works[j]; !waiting {
			q.order = append(q.order, j)
		}
		q.works[j] = append(q.works[j], ws...)
		s.mu.Unlock()
		ok = false
	}
	return ok
}

func (s *Service) skip(handle string, ws []*tell.Work) bool {
	for _, w := range ws {
		kept, err := w.Skip(handle)
		if err != nil {
			s.log.Warn("chain-status: keeping a delivery for an instance's start; again later", "instance", handle, "error", err)
			return false
		}
		if !kept {
			return false
		}
	}
	return true
}

func (s *Service) ended(ws []*tell.Work) {
	var done []*tell.Work
	s.mu.Lock()
	for _, w := range ws {
		if s.owed[w]--; s.owed[w] <= 0 {
			delete(s.owed, w)
			done = append(done, w)
		}
	}
	s.mu.Unlock()
	for _, w := range done {
		w.Done()
	}
}

// deliver: the status j asks for, as the chain holds it now, through handle's CHECK and COMMIT. → the
// kernel's refusal code ("" taken, or the same answer's thread there already, or nothing held to
// deliver); an error is the host's (tried again).
func (s *Service) deliver(handle string, j job) (string, error) {
	var vout *uint32
	if j.out {
		vout = &j.vout
	}
	body, err := s.c.Chain.StatusBody(s.ctx, j.txid, vout)
	if err != nil || body == nil {
		return "", err
	}
	arrival := map[string]any{"answer": map[string]any{"from": "chain", "name": FollowName(j.txid), "body": body}, "time": stamp(time.Now())}
	var code string
	err = s.c.Pool.Job(s.ctx, handle, func(w *pool.Writer) error {
		var err error
		code, err = deliverOne(w, arrival)
		return err
	})
	if err != nil {
		return "", err
	}
	switch code {
	case "", "ERR_NOT_NEWER", "ERR_NOT_SUBSCRIBED":
	default:
		s.log.Warn("chain-status: a status refused by the instance", "instance", handle, "txid", j.txid.String(), "code", code)
	}
	return code, nil
}

func deliverOne(w *pool.Writer, arrival map[string]any) (string, error) {
	r, err := w.Check(arrival)
	if err != nil {
		return "", err
	}
	if r.Error != "" {
		return "", fmt.Errorf("check: %s", r.Error)
	}
	fs, err := dagcbor.Fields(r.OK)
	if err != nil {
		return "", err
	}
	if ref, ok := fs["response"]; ok {
		return refusalCode(ref)
	}
	if _, ok := fs["thread"]; ok {
		return "", nil
	}
	if _, ok := fs["ready"]; !ok {
		return "", errors.New("check answered neither a response, thread nor ready")
	}
	cm, err := w.Commit(arrival, r)
	if err != nil {
		return "", err
	}
	if cm.Reply.Error != "" {
		return "", fmt.Errorf("commit: %s", cm.Reply.Error)
	}
	cf, err := dagcbor.Fields(cm.Reply.OK)
	if err != nil {
		return "", err
	}
	if ref, ok := cf["response"]; ok {
		return refusalCode(ref)
	}
	return "", nil
}

// refusalCode: a refusal's code, read from the kernel's JSON body ("?": a refusal with none).
func refusalCode(raw dagcbor.Raw) (string, error) {
	r, err := kernel.ParseResponse(raw)
	if err != nil {
		return "", err
	}
	if c := r.Code(); c != "" {
		return c, nil
	}
	return "?", nil
}

func stamp(t time.Time) []any { return []any{t.Unix(), int64(t.Nanosecond())} }
