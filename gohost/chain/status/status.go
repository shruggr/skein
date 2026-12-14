// Package status is the host's CHAIN-STATUS SERVICE: a durable service of the host's tool
// (gohost/tell), named `chain-status`, that brings the chain's messages to every instance following a
// transaction, as requests to the chain app's rows there.
//
// FOLLOWING: an instance follows a transaction by the chain app's fact `chain/tx/<txid hex>`
// (store.ChainTxPrefix: a BEEF of the transaction, or zeros), and holds a proven spend by
// `chain/spend/<txid hex>.<vout>` (store.ChainSpendPrefix). The store keeps a name key for every such
// fact of a set (store.Named, store.Engine.Holders): who follows a transaction, who holds a spend.
// (A package of its own, beside gohost/chain: it drives instances through the pool, which the chain
// package's own users' tests import.)
//
// TOLD A SAVE, the service works each of its facts:
//   - the chain's `chain/proof/tx/<txid>` naming a BUMP record (the transaction proven on our best
//     chain): each follower of the transaction gets the PROOF message, POST
//     /chain/proof/<txid hex>/<v>, its body the BUMP the chain holds (chain.Service.Bump);
//   - the chain's `chain/spend/<txid>.<vout>` naming a spender: each follower of txid gets the SPEND
//     message, POST /chain/spend/<txid hex>.<vout>/<v>, its body the spender's BEEF with its BUMP
//     (chain.Service.SpendBeef);
//   - the chain's `chain/header/height/<n>` replacing a header (a reorg): each transaction proven
//     under the replaced header's merkle root (`chain/proof/root/<old root>/`, the version before
//     read: every version is kept) gets the STALE message, POST /chain/stale/<txid hex>/<v>, its
//     body a header on the active chain — the 80-byte header now best at that height, or the tip's
//     when the best chain has none there (a heavier branch shorter than ours) (chain.Service.HeaderAt)
//     — to each follower of the transaction and each holder of a spend of one of its inputs; the
//     follower's chain app asks the chain again about the proof it holds;
//   - the `chain` instance's `chain/rejected/<txid>` (the signed rejection statement the chain app
//     made there): the stated record AS IS, to each follower of the transaction;
//   - an instance's FIRST version of `chain/tx/<txid>` (it began following): to that instance, the
//     proof message when the chain holds the transaction proven, the rejection statement when the
//     `chain` instance holds one, and the spend message of each output the chain holds a spender of.
//
// `<v>` is the version of the chain fact that caused the message (its 8-byte counter, decimal): the
// same for a redelivery of the same save, another for a new save. The chain app does not read it.
//
// A DELIVERY enters the request at the follower — {request: {record, base: 0}}, the record unsigned
// {kind: request, payload: {method: POST, path, query: "", headers, body}} for a proof, stale or spend
// message, the stated record for a rejection — one call and its write in a job (pool.Writer.Enter).
// The follower's chain app checks every proof and header with the chain itself, so nothing the
// service says is trusted; a delivery too many is the same request (the same thread) or one refused
// check. The bodies are read from the chain as it is NOW: a proof gone since is not sent.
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
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// Name: the service's name (its progress and records in the tool).
const Name = "chain-status"

// RejectedPrefix: the `chain` instance's rejection statements, `chain/rejected/<txid hex>`.
const RejectedPrefix = chain.App + "/rejected/"

// ChainInstance: the handle of the instance whose rejection statements are delivered (host.ChainInstance).
const ChainInstance = store.ChainSource

// The chain app's message paths.
const (
	ProofPath = "/chain/proof/"
	StalePath = "/chain/stale/"
	SpendPath = "/chain/spend/"
)

// Config of a Service. Pool, Store and Chain are required.
type Config struct {
	Pool  *pool.Pool
	Store store.Engine
	Chain *chain.Service
	// Log: nil → slog.Default().
	Log *slog.Logger
}

type kind uint8

const (
	kProof kind = iota + 1
	kStale
	kSpend
	kReject
)

// job: one message to an instance: its kind, its transaction (and output, for a spend; height, for
// a stale proof), the version of the chain fact that caused it, the rejection record's CID.
type job struct {
	kind   kind
	txid   chainhash.Hash
	vout   uint32
	height uint32
	ver    uint64
	rec    string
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

	// Test hook (nil in use): after each delivery, the path delivered ("" nothing to deliver) and
	// its outcome code ("" taken).
	onDeliver func(handle, path, code string, err error)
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

// Service: the status service as the tool takes it: durable; the chain's proof, spend and height
// facts, the `chain` instance's rejections, and every instance's follow facts.
func (s *Service) Service() tell.Service {
	return tell.Service{Name: Name, Durable: true, Handle: s.told, Patterns: []tell.Pattern{
		{Chain: true, Prefix: chain.ProofTxPrefix}, {Chain: true, Prefix: chain.SpendPrefix}, {Chain: true, Prefix: chain.HeightPrefix},
		{Source: ChainInstance, Prefix: RejectedPrefix}, {Prefix: store.ChainTxPrefix}}}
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
		s.log.Warn("chain-status: reading a told save's recipients; again later", "save", w.Number, "error", err)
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
	to := func(name string, j job) error {
		hs, err := s.c.Store.Holders(name)
		if err != nil {
			return err
		}
		for _, h := range hs {
			add(target{h, j})
		}
		return nil
	}
	for _, fa := range w.Facts {
		switch {
		case !fa.Chain && fa.Source == ChainInstance && strings.HasPrefix(fa.Name, RejectedPrefix):
			txid, ok := hashOf(strings.TrimPrefix(fa.Name, RejectedPrefix))
			if !ok {
				continue
			}
			c, err := s.factCID(w, fa)
			if err != nil {
				return nil, err
			}
			if err := to(FollowName(txid), job{kind: kReject, txid: txid, rec: c.KeyString()}); err != nil {
				return nil, err
			}
		case !fa.Chain && strings.HasPrefix(fa.Name, store.ChainTxPrefix):
			txid, ok := hashOf(strings.TrimPrefix(fa.Name, store.ChainTxPrefix))
			if !ok || (w.For != "" && w.For != fa.Source) {
				continue
			}
			first, err := s.first(fa)
			if err != nil {
				return nil, err
			}
			if !first {
				continue
			}
			js, err := s.catchUp(txid)
			if err != nil {
				return nil, err
			}
			for _, j := range js {
				add(target{fa.Source, j})
			}
		case fa.Chain && strings.HasPrefix(fa.Name, chain.ProofTxPrefix):
			txid, ok := hashOf(strings.TrimPrefix(fa.Name, chain.ProofTxPrefix))
			if !ok {
				continue
			}
			c, err := s.factCID(w, fa)
			if err != nil {
				return nil, err
			}
			if chain.IsZero(c) {
				continue // gone stale: the height fact's save brings the stale message
			}
			if err := to(FollowName(txid), job{kind: kProof, txid: txid, ver: verOf(fa)}); err != nil {
				return nil, err
			}
		case fa.Chain && strings.HasPrefix(fa.Name, chain.SpendPrefix):
			txid, vout, ok := outpointOf(strings.TrimPrefix(fa.Name, chain.SpendPrefix))
			if !ok {
				continue
			}
			c, err := s.factCID(w, fa)
			if err != nil {
				return nil, err
			}
			if chain.IsZero(c) {
				continue // the spender's proof went stale: the height fact's save brings the stale message
			}
			if err := to(FollowName(txid), job{kind: kSpend, txid: txid, vout: vout, ver: verOf(fa)}); err != nil {
				return nil, err
			}
		case fa.Chain && strings.HasPrefix(fa.Name, chain.HeightPrefix):
			ts, err := s.stale(fa)
			if err != nil {
				return nil, err
			}
			for _, t := range ts {
				add(t)
			}
		}
	}
	return out, nil
}

// factCID: the CID a told fact's version names (its value).
func (s *Service) factCID(_ *tell.Work, fa store.Fact) (cid.Cid, error) {
	return store.FactCID(s.c.Store, fa)
}

// first: whether an instance fact's told version is its first.
func (s *Service) first(fa store.Fact) (bool, error) {
	v, err := s.c.Store.View(fa.Source)
	if err != nil {
		return false, err
	}
	defer v.Close()
	f, ok, err := store.First(v, fa.Name)
	if err != nil || !ok {
		return false, err
	}
	tick, i, err := store.ParseInstanceVersion(fa.Version)
	if err != nil {
		return false, err
	}
	return f.Tick == tick && f.I == i, nil
}

// catchUp: the messages an instance that began following txid is owed now: the proof the chain holds,
// the `chain` instance's rejection, each spender the chain holds.
func (s *Service) catchUp(txid chainhash.Hash) ([]job, error) {
	var js []job
	p, err := s.c.Chain.Latest(chain.ProofTxName(txid))
	if err != nil {
		return nil, err
	}
	if p != nil && !chain.IsZero(p.CID) {
		js = append(js, job{kind: kProof, txid: txid, ver: p.Version})
	}
	r, err := s.rejection(txid)
	if err != nil {
		return nil, err
	}
	if r.Defined() {
		js = append(js, job{kind: kReject, txid: txid, rec: r.KeyString()})
	}
	sp, err := s.c.Chain.Under(chain.SpendPrefix + txid.String() + ".")
	if err != nil {
		return nil, err
	}
	for _, f := range sp {
		_, vout, ok := outpointOf(strings.TrimPrefix(f.Name, chain.SpendPrefix))
		if ok && !chain.IsZero(f.CID) {
			js = append(js, job{kind: kSpend, txid: txid, vout: vout, ver: f.Version})
		}
	}
	return js, nil
}

// rejection: the `chain` instance's latest rejection statement of txid, its record's CID (cid.Undef:
// none).
func (s *Service) rejection(txid chainhash.Hash) (cid.Cid, error) {
	v, err := s.c.Store.View(ChainInstance)
	if err != nil {
		return cid.Undef, err
	}
	defer v.Close()
	f, ok, err := store.Latest(v, RejectedPrefix+txid.String())
	if err != nil || !ok {
		return cid.Undef, err
	}
	return f.Record, nil
}

// stale: the stale messages a told height fact asks for: the header it replaced (the version before)
// had a merkle root; each transaction proven under it, to its followers and the holders of a spend
// of one of its inputs.
func (s *Service) stale(fa store.Fact) ([]target, error) {
	height, err := strconv.ParseUint(strings.TrimPrefix(fa.Name, chain.HeightPrefix), 10, 32)
	if err != nil {
		return nil, nil
	}
	ver := verOf(fa)
	vs, err := s.c.Chain.Versions(fa.Name)
	if err != nil {
		return nil, err
	}
	var before *chain.Record
	for _, r := range vs {
		if r.Version < ver {
			before = r
		}
	}
	if before == nil || chain.IsZero(before.CID) {
		return nil, nil
	}
	old, err := s.c.Chain.Block(before.CID)
	if err != nil {
		return nil, err
	}
	if len(old) != 80 {
		return nil, fmt.Errorf("chain-status: %s version %d: no header block held", fa.Name, before.Version)
	}
	var root chainhash.Hash
	copy(root[:], old[36:68])
	proven, err := s.c.Chain.Under(chain.App + "/proof/root/" + root.String() + "/")
	if err != nil {
		return nil, err
	}
	var out []target
	for _, p := range proven {
		i := strings.LastIndexByte(p.Name, '/')
		txid, ok := hashOf(p.Name[i+1:])
		if !ok {
			continue
		}
		j := job{kind: kStale, txid: txid, height: uint32(height), ver: ver}
		names := []string{FollowName(txid)}
		if tx, err := s.c.Chain.Tx(s.ctx, txid); err == nil {
			for _, in := range tx.Inputs {
				names = append(names, store.ChainSpendPrefix+fmt.Sprintf("%s.%d", in.SourceTXID, in.SourceTxOutIndex))
			}
		} else if !errors.Is(err, chain.ErrUnknown) {
			return nil, err
		}
		for _, n := range names {
			hs, err := s.c.Store.Holders(n)
			if err != nil {
				return nil, err
			}
			for _, h := range hs {
				out = append(out, target{h, j})
			}
		}
	}
	return out, nil
}

// FollowName: a transaction's follow fact, `chain/tx/<txid hex>`.
func FollowName(txid chainhash.Hash) string { return store.ChainTxPrefix + txid.String() }

// verOf: a chain fact version's counter (its 8 bytes, big-endian).
func verOf(fa store.Fact) uint64 {
	var n uint64
	for _, b := range fa.Version {
		n = n<<8 | uint64(b)
	}
	return n
}

func hashOf(hex string) (chainhash.Hash, bool) {
	h, err := chainhash.NewHashFromHex(hex)
	if err != nil || len(hex) != 64 {
		return chainhash.Hash{}, false
	}
	return *h, true
}

// outpointOf: `<txid hex>.<vout>`.
func outpointOf(s string) (chainhash.Hash, uint32, bool) {
	t, o, ok := strings.Cut(s, ".")
	if !ok {
		return chainhash.Hash{}, 0, false
	}
	h, ok := hashOf(t)
	if !ok {
		return chainhash.Hash{}, 0, false
	}
	n, err := strconv.ParseUint(o, 10, 32)
	if err != nil {
		return chainhash.Hash{}, 0, false
	}
	return h, uint32(n), true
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
		path, code, err := s.deliver(handle, j)
		if s.onDeliver != nil {
			s.onDeliver(handle, path, code, err)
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

// record: the request record j delivers, as the chain holds it now (nil: nothing to deliver — a
// proof or spender gone since, the rejection not held).
func (s *Service) record(j job) (any, string, error) {
	msg := func(path string, body []byte) (any, string, error) {
		rec := front.Record{Method: http.MethodPost, Path: path, Headers: map[string]string{"content-type": "application/octet-stream"}, Body: body}
		return map[string]any{"kind": "request", "payload": rec.Payload()}, path, nil
	}
	v := "/" + strconv.FormatUint(j.ver, 10)
	switch j.kind {
	case kProof:
		b, err := s.c.Chain.Bump(s.ctx, j.txid)
		if err != nil || b == nil {
			return nil, "", err
		}
		return msg(ProofPath+j.txid.String()+v, b)
	case kSpend:
		b, err := s.c.Chain.SpendBeef(s.ctx, j.txid, j.vout)
		if err != nil || b == nil {
			return nil, "", err
		}
		return msg(fmt.Sprintf("%s%s.%d%s", SpendPath, j.txid, j.vout, v), b)
	case kStale:
		// A header on the active chain: the best chain's at that height, or — a reorg to a heavier
		// branch shorter than ours left none there — the tip's. It only makes the follower's chain
		// app ask the chain again about the proof it holds.
		b, err := s.c.Chain.HeaderAt(j.height)
		if err == nil && b == nil {
			b, err = s.c.Chain.HeaderAt(s.c.Chain.Tip().Height)
		}
		if err != nil || b == nil {
			return nil, "", err
		}
		return msg(StalePath+j.txid.String()+v, b)
	case kReject:
		c, err := cid.Cast([]byte(j.rec))
		if err != nil {
			return nil, "", err
		}
		v, err := s.c.Store.View(ChainInstance)
		if err != nil {
			return nil, "", err
		}
		defer v.Close()
		b, ok, err := v.Get(c.Bytes())
		if err != nil || !ok {
			return nil, "", err
		}
		return dagcbor.Raw(b), RejectedPrefix + j.txid.String(), nil
	}
	return nil, "", nil
}

// deliver: the message j asks for, as the chain holds it now, as a request to handle — one call on
// its writer, in one job, its step written (pool.Writer.Enter). → the path delivered ("" nothing to
// deliver) and the kernel's refusal code ("" taken, or the same request's thread there already); an
// error is the host's (tried again).
func (s *Service) deliver(handle string, j job) (string, string, error) {
	rec, path, err := s.record(j)
	if err != nil || rec == nil {
		return "", "", err
	}
	arrival := map[string]any{"request": map[string]any{"record": rec, "base": int64(0)}}
	var code string
	err = s.c.Pool.Job(s.ctx, handle, func(w *pool.Writer) error {
		var err error
		code, err = deliverOne(w, arrival)
		return err
	})
	if err != nil {
		return path, "", err
	}
	if code != "" {
		s.log.Warn("chain-status: a message refused by the instance", "instance", handle, "path", path, "code", code)
	}
	return path, code, nil
}

func deliverOne(w *pool.Writer, arrival map[string]any) (string, error) {
	e, err := w.Enter(arrival, time.Now())
	if err != nil {
		return "", err
	}
	if e.Response != nil && e.Response.Status >= 400 {
		return refusalCode(*e.Response), nil
	}
	return "", nil
}

// refusalCode: a refusal's code, read from the kernel's JSON body ("?": a response with none).
func refusalCode(r kernel.Response) string {
	if c := r.Code(); c != "" {
		return c
	}
	return "?"
}
