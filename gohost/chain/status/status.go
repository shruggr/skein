// Package status is the host's CHAIN-STATUS SERVICE: a durable service of the host's tool
// (gohost/tell), named `chain-status`, that brings the chain's messages to every instance following a
// transaction, as requests to the chain app's rows there.
//
// FOLLOWING: an instance's chain app states `chain/tx/<txid hex>` for every transaction of a BEEF
// it submitted (store.ChainTxPrefix: the transaction's block, or zeros once rejected), and
// `chain/height/<n>` for every height it holds a proof at (store.ChainHeightPrefix: the merkle
// roots it took there). The store keeps a name key for every such fact of a set (store.Named,
// store.Engine.Holders): who follows a transaction, who holds a proof at a height.
// (A package of its own, beside gohost/chain: it drives instances through the pool, which the chain
// package's own users' tests import.)
//
// PROVEN is never stored: a transaction is proven while a proof of it the chain holds has the root of
// our header at that proof's height. The service asks the chain which transactions a save makes
// proven (chain.Service.ProvenBy), after the save landed, from the chain as it is then.
//
// TOLD A SAVE, the service works each of its facts:
//   - the chain's `chain/proof/tx/<txid>` (a proof given): when the transaction is proven now, each
//     follower of it gets the PROOF message, POST /chain/proof/<txid hex>/<v>, its body the BUMP that
//     proves it (chain.Service.Bump), and each follower of a transaction it spends an output of gets
//     the SPEND message, POST /chain/spend/<txid hex>.<vout>/<v>, its body the BEEF of the output's
//     proven spender with its BUMP (chain.Service.SpendBeef);
//   - the chain's `chain/header/height/<n>` (a header taken or replaced at n): each instance holding
//     `chain/height/<n>` gets the HEADER message, POST /chain/header/<n>/<v>, its body the 80-byte
//     header best at n now, or the tip's when the best chain has none there (a heavier branch
//     shorter than ours) (chain.Service.HeaderAt); the instance's chain app asks the chain about it
//     and moves its proofs at n to the header's root. And each transaction with a proof stored under
//     that header's root, proven now, is worked as a proof given: its PROOF message and the SPEND
//     messages of the outputs it spends (a proof given before its header reaches the followers here);
//   - an instance's FIRST version of `chain/tx/<txid>` (it began following): to that instance, the
//     proof message when the chain holds the transaction proven, the rejection when the
//     service keeps one (below), and the spend message of each output the chain holds a spender of.
//
// `<v>` is the version of the chain fact that caused the message (its 8-byte counter, decimal): the
// same for a redelivery of the same save, another for a new save. The chain app does not read it.
//
// A REJECTION is no fact of the chain: it is the broadcaster's word, one request signed with its own
// key (host.Host.Reject: POST /chain/rejected/<txid hex>, addressed to anyone). Reject takes it and
// keeps it in the service's own list (tell.List), one row per transaction, the latest rejection of it:
// `<txid hex>` → dag-cbor {record: the signed request's bytes, owed: [each instance holding the
// transaction that has not answered it yet]}. The same bytes go to every follower. A kernel answer
// ends a delivery and takes the instance out of `owed`; one that does not run stays in it and gets the
// rejection at its start (Instance); what a stop or a crash left is delivered from the host's start on
// (Start). The row stays when nothing is owed: an instance that begins following later is handed it.
//
// A DELIVERY enters the request at the follower — {request: {record, base: 0}}, the record unsigned
// {kind: request, payload: {method: POST, path, query: "", headers, body}} for a proof, header or spend
// message, the signed request as it was kept for a rejection — one call and its write in a job
// (pool.Writer.Enter). The follower's chain app checks every proof and header with the chain itself,
// and its kernel a rejection's signature and role, so nothing the service says is trusted; a delivery
// too many is the same request (the same thread) or one refused check. The bodies are read from the chain as it is NOW: a proof gone since is not sent.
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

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

// The chain app's message paths.
const (
	ProofPath  = "/chain/proof/"
	HeaderPath = "/chain/header/"
	SpendPath  = "/chain/spend/"
	RejectPath = "/chain/rejected/" // a rejection's, signed: host.Host.Reject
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
	kHeader
	kSpend
	kReject
)

// job: one message to an instance: its kind, its transaction (and output, for a spend) or its height
// (a header), the version of the chain fact that caused it (none for a rejection).
type job struct {
	kind   kind
	txid   chainhash.Hash
	vout   uint32
	height uint32
	ver    uint64
}

// queue: an instance's deliveries. A job with no Work is a rejection owed by its row (rejection.owed).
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
	tool   *tell.Tool // Start's

	// rejMu: the kept rejections' rows are read and written under it, a rejection's holders read with
	// its row's write, so an instance beginning to follow is in that read or finds the row (catchUp).
	rejMu sync.Mutex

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

// Service: the status service as the tool takes it: durable; the chain's proof and height facts, and
// every instance's chain/tx facts. An instance's start: the rejections owed to it.
func (s *Service) Service() tell.Service {
	return tell.Service{Name: Name, Durable: true, Handle: s.told, Instance: s.instance, Patterns: []tell.Pattern{
		{Chain: true, Prefix: chain.ProofTxPrefix}, {Chain: true, Prefix: chain.HeightPrefix}, {Prefix: store.ChainTxPrefix}}}
}

// Start: the service over the host's tool, before the tool's own Start: every rejection still owed is
// queued to the instances it is owed to.
func (s *Service) Start(t *tell.Tool) error {
	s.mu.Lock()
	if s.closed || s.tool != nil {
		s.mu.Unlock()
		return errors.New("chain-status: closed or started already")
	}
	s.tool = t
	s.mu.Unlock()
	if err := s.queueOwed(""); err != nil {
		return fmt.Errorf("chain-status: the rejections owed: %w", err)
	}
	return nil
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

// queueLocked: j queued to handle for w; w nil: a rejection its row says is owed.
func (s *Service) queueLocked(handle string, j job, w *tell.Work) {
	q := s.queues[handle]
	if q == nil {
		q = &queue{works: map[job][]*tell.Work{}}
		s.queues[handle] = q
	}
	ws, waiting := q.works[j]
	if !waiting {
		q.order = append(q.order, j)
		q.works[j] = nil
	}
	if w == nil {
		return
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
	// proven: each transaction the chain save fa makes proven now (chain.Service.ProvenBy): the
	// PROOF message to its followers, the SPEND message of each output it spends to theirs.
	proven := func(fa store.Fact) error {
		ids, err := s.c.Chain.ProvenBy(s.ctx, fa.Name)
		if err != nil {
			return err
		}
		ver := verOf(fa)
		for _, txid := range ids {
			if err := to(FollowName(txid), job{kind: kProof, txid: txid, ver: ver}); err != nil {
				return err
			}
			tx, err := s.c.Chain.Tx(s.ctx, txid)
			if err != nil {
				return err
			}
			for _, in := range tx.Inputs {
				if in.SourceTXID == nil || (in.SourceTXID.IsEqual(&chainhash.Hash{}) && in.SourceTxOutIndex == 0xffffffff) {
					continue // a coinbase's input spends nothing
				}
				if err := to(FollowName(*in.SourceTXID), job{kind: kSpend, txid: *in.SourceTXID, vout: in.SourceTxOutIndex, ver: ver}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, fa := range w.Facts {
		switch {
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
			js, err := s.catchUp(w.List(), txid)
			if err != nil {
				return nil, err
			}
			for _, j := range js {
				add(target{fa.Source, j})
			}
		case fa.Chain && strings.HasPrefix(fa.Name, chain.ProofTxPrefix):
			if err := proven(fa); err != nil {
				return nil, err
			}
		case fa.Chain && strings.HasPrefix(fa.Name, chain.HeightPrefix):
			digits := strings.TrimPrefix(fa.Name, chain.HeightPrefix)
			height, err := strconv.ParseUint(digits, 10, 32)
			if err != nil {
				continue
			}
			if err := to(store.ChainHeightPrefix+digits, job{kind: kHeader, height: uint32(height), ver: verOf(fa)}); err != nil {
				return nil, err
			}
			if err := proven(fa); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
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

// catchUp: the messages an instance that began following txid is owed now: its proof when the chain
// holds it proven, the rejection kept of it (list), each output's spender proven.
func (s *Service) catchUp(list tell.List, txid chainhash.Hash) ([]job, error) {
	var js []job
	p, err := s.c.Chain.Latest(chain.ProofTxName(txid))
	if err != nil {
		return nil, err
	}
	if p != nil {
		proven, err := s.c.Chain.Proven(s.ctx, txid)
		if err != nil {
			return nil, err
		}
		if proven {
			js = append(js, job{kind: kProof, txid: txid, ver: p.Version})
		}
	}
	s.rejMu.Lock()
	r, err := readRejection(list, txid)
	s.rejMu.Unlock()
	if err != nil {
		return nil, err
	}
	if r != nil {
		js = append(js, job{kind: kReject, txid: txid})
	}
	sp, err := s.c.Chain.Under(chain.SpendPrefix + txid.String() + ".")
	if err != nil {
		return nil, err
	}
	for _, f := range sp {
		_, vout, ok := outpointOf(strings.TrimPrefix(f.Name, chain.SpendPrefix))
		if !ok {
			continue
		}
		b, err := s.c.Chain.SpendBeef(s.ctx, txid, vout)
		if err != nil {
			return nil, err
		}
		if b != nil {
			js = append(js, job{kind: kSpend, txid: txid, vout: vout, ver: f.Version})
		}
	}
	return js, nil
}

// FollowName: an instance's fact of a transaction, `chain/tx/<txid hex>`.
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
		path, code, err := s.deliver(handle, j, len(ws) == 0)
		if s.onDeliver != nil {
			s.onDeliver(handle, path, code, err)
		}
		if errors.Is(err, pool.ErrStopped) {
			if s.skip(handle, ws) && s.leaveOwed(handle, j) {
				s.ended(ws)
				continue
			}
		} else if err == nil {
			s.ended(ws)
			continue
		} else if s.ctx.Err() == nil {
			s.log.Warn("chain-status: a delivery not ended; again later", "instance", handle, "txid", j.txid.String(), "height", j.height, "error", err)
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
// proof or spender gone since). A rejection's is its row's (deliver).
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
	case kHeader:
		// A header on the active chain: the best chain's at that height, or — a reorg to a heavier
		// branch shorter than ours left none there — the tip's.
		b, err := s.c.Chain.HeaderAt(j.height)
		if err == nil && b == nil {
			b, err = s.c.Chain.HeaderAt(s.c.Chain.Tip().Height)
		}
		if err != nil || b == nil {
			return nil, "", err
		}
		return msg(HeaderPath+strconv.FormatUint(uint64(j.height), 10)+v, b)
	}
	return nil, "", nil
}

// deliver: the message j asks for, as the chain holds it now, as a request to handle — one call on
// its writer, in one job, its step written (pool.Writer.Enter). → the path delivered ("" nothing to
// deliver) and the kernel's refusal code ("" taken, or the same request's thread there already); an
// error is the host's (tried again). A rejection: the one kept now, and once answered no longer owed to
// handle; owed (no Work asked for it): only while its row says it is.
func (s *Service) deliver(handle string, j job, owed bool) (string, string, error) {
	var rec any
	var path string
	var kept *rejection
	var err error
	if j.kind == kReject {
		if kept, err = s.kept(j.txid); err != nil || kept == nil || (owed && !slices.Contains(kept.owed, handle)) {
			return "", "", err
		}
		rec, path = dagcbor.Raw(kept.record), RejectPath+j.txid.String()
	} else if rec, path, err = s.record(j); err != nil || rec == nil {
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
	if kept != nil {
		if err := s.settle(handle, j.txid, kept.record); err != nil {
			return path, "", err
		}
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
