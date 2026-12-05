// Package chain is the host's side of the kernel's `chain` service and the install's node's other
// inputs (step1-plan.md WP-H6; wp/H6-plan.md; the contracts wp/K5-build.md and wp/C1-build.md).
//
// The node is an instance like any other: the chain app, its own log, one writer. An instance with
// no chain app of its own gets "the chain" from the kernel as a service. While such an instance's
// CHECK runs, its kernel asks the host to register a transaction (`{op: "register", body,
// callback}`); this package runs the NODE's CHECK of the register arrival on a nested view (any
// number at once), keeps the node's READY under a ticket of that CHECK, and when the instance's
// CHECK ends in a hand-off commits those READYs on the node's commit queue — the one ordering point,
// where the node rechecks what can go stale. While an instance's unlogged call (a check at CHECK, a
// read) asks for the node's facts (`{op: "events", …query}`, the kernel's `chain` import; never a
// step: the kernel refuses it there), this package reads them with the kernel's `events` on a nested
// VIEW of the node and hands the rows back as they are (overlay-facts step 1). It also hands the
// node its other inputs: headers (through the host's header holder), proofs, and broadcasts what
// the node records to a Broadcaster.
//
// Nothing here reads a BEEF, a transaction, a header or a merkle path, signs anything, or decides
// which transaction is valid or which claim wins: the node's own code does. Nothing of the node's
// state is kept in host memory beyond a CHECK's tickets.
//
// Watches (watches.go, plan-facts-index step 5) carries an app's watch facts to the node as watch
// requests; the node's own code checks them and decides who is told. An app's submit facts are
// the host's (host/submits.go): submitted to the app's own submit row, they reach the node by `register`.
package chain

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

// Config of a Service. Node and Network are required.
type Config struct {
	// Node: the node's handle (the instance whose image installs the chain app).
	Node string
	// Network: the node's network ("regtest" in step 1).
	Network string
	// Broadcaster: where the node's broadcasts go; it must not block (it is called inside the
	// node's turn). Nil: each broadcast is logged (Info) and sent nowhere.
	Broadcaster Broadcaster
	// Log: nil → slog.Default().
	Log *slog.Logger
}

// Service: the chain service over one pool and one node. Safe for concurrent use.
type Service struct {
	p       *pool.Pool
	node    string
	network string
	bc      Broadcaster
	log     *slog.Logger

	mu  sync.Mutex // guards cur
	cur *collector // the register commit the node's job is making now (HandOff), or nil

	hmu sync.Mutex // header runs one at a time (TakeHeaders)
}

// New: a Service over p for the node c.Node. The pool is made first; its Config.Chain calls
// Answer and its sink calls Notices (H8 wires both).
func New(p *pool.Pool, c Config) (*Service, error) {
	if p == nil {
		return nil, errors.New("chain: a pool is required")
	}
	if c.Node == "" || c.Network == "" {
		return nil, errors.New("chain: Config.Node and Config.Network are required")
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{p: p, node: c.Node, network: c.Network, bc: c.Broadcaster, log: log}, nil
}

// Node: the node's handle.
func (s *Service) Node() string { return s.node }

var errWant = errors.New(`chain: want {op: "register", body: <bytes>, callback: <text>} | {op: "events", …query}`)

// Answer: the kernel's `chain` request (K5) — the pool's Config.Chain. v is the dag-cbor map the
// kernel sent; the answer a dag-cbor map, or an error whose text the kernel carries in its refusal
// (a row's check). It runs on the requesting kernel's goroutine
// with the ctx of that kernel's View or Job; from names the requesting instance (the watcher) and
// is the only way to borrow a kernel here.
func (s *Service) Answer(ctx context.Context, from *pool.Asker, v []byte) ([]byte, error) {
	m, err := dagcbor.Map(v)
	if err != nil {
		return nil, errWant
	}
	switch m["op"] {
	case "register":
		body, okb := m["body"].([]byte)
		callback, okc := m["callback"].(string)
		if !okb || !okc {
			return nil, errWant
		}
		return s.register(ctx, from, body, callback)
	case "events":
		q := make(map[string]any, len(m))
		for k, x := range m {
			if k != "op" {
				q[k] = x
			}
		}
		return s.events(ctx, from, q)
	}
	return nil, errWant
}

// events: the node's facts for an unlogged call: the kernel's `events` with q on a nested VIEW of the
// node (no slot, never waits; no node code runs) → {rows: <the node kernel's answer as given>}. The
// asking kernel checked the frame (an events query under chain/); the node's kernel checks the query.
func (s *Service) events(ctx context.Context, from *pool.Asker, q map[string]any) ([]byte, error) {
	var r kernel.Reply
	err := from.View(ctx, s.node, func(c *pool.Call) error {
		var err error
		r, err = c.Op("events", q)
		return err
	})
	if errors.Is(err, pool.ErrNoState) {
		return nil, fmt.Errorf("chain: the chain node %s has no state", s.node)
	}
	if err != nil {
		return nil, fmt.Errorf("chain: the node's events: %w", err)
	}
	if r.Error != "" {
		return nil, fmt.Errorf("chain: the node's events: %s", r.Error)
	}
	return dagcbor.Encode(map[string]any{"rows": dagcbor.Raw(r.OK)})
}

// register: the node's CHECK of the register arrival on a nested view; READY kept under a ticket of
// the CHECK in ctx → {pass: {ticket}}; the node's refusal → {reject: {status, code?, reason}}.
func (s *Service) register(ctx context.Context, from *pool.Asker, body []byte, callback string) ([]byte, error) {
	t := ticketsOf(ctx)
	if t == nil {
		return nil, errors.New("chain: a registration is taken only inside a check the host can hand off (no ticket table)")
	}
	if t.isClosed() {
		return nil, errClosed
	}
	handle := from.Handle()
	arrival := registerArrival(handle, callback, body, time.Now())
	r, err := s.nodeCheck(ctx, from, arrival)
	if err != nil {
		return nil, err
	}
	fs, err := dagcbor.Fields(r.OK)
	if err != nil {
		return nil, fmt.Errorf("chain: the chain node answered neither ready nor refused: %v", err)
	}
	if ready, ok := fs["ready"]; ok && len(fs) == 1 {
		ticket, err := t.keep(kept{ready: append(dagcbor.Raw(nil), ready...), handle: handle, callback: callback})
		if err != nil {
			return nil, err
		}
		return dagcbor.Encode(map[string]any{"pass": map[string]any{"ticket": ticket[:]}})
	}
	if refused, ok := fs["refused"]; ok && len(fs) == 1 {
		rm, err := dagcbor.Map(refused)
		if err != nil {
			return nil, fmt.Errorf("chain: the chain node's refusal: %v", err)
		}
		reject := map[string]any{"status": rm["status"], "reason": rm["reason"]}
		if code, ok := rm["code"]; ok && code != nil {
			reject["code"] = code
		}
		return dagcbor.Encode(map[string]any{"reject": reject})
	}
	return nil, fmt.Errorf("chain: the chain node answered neither ready nor refused: %s", describe(fs))
}

// nodeCheck: CHECK of arrival on a nested VIEW of the node (no slot, never waits).
func (s *Service) nodeCheck(ctx context.Context, from *pool.Asker, arrival any) (kernel.Reply, error) {
	var r kernel.Reply
	err := from.View(ctx, s.node, func(c *pool.Call) error {
		var err error
		r, err = c.Check(arrival)
		return err
	})
	if err != nil {
		return kernel.Reply{}, s.viewFailed(err)
	}
	if r.Error != "" {
		return kernel.Reply{}, fmt.Errorf("chain: the chain node answered neither ready nor refused: %s", r.Error)
	}
	return r, nil
}

func (s *Service) viewFailed(err error) error {
	if errors.Is(err, pool.ErrNoState) {
		return fmt.Errorf("chain: the chain node %s has no state", s.node)
	}
	return fmt.Errorf("chain: the chain node's check failed: %w", err)
}

// registerArrival: C1's register arrival (wp/C1-build.md), built from the asker's handle and the
// request's callback and body only; the body is handed on as given. The handle is escaped as the
// callback is: a handle may hold &, +, %, =, # (ruling Q6).
func registerArrival(handle, callback string, body []byte, now time.Time) map[string]any {
	return map[string]any{
		"request": map[string]any{"kind": "request", "payload": map[string]any{
			"method":  "POST",
			"path":    "/chain/register",
			"query":   "?watcher=" + url.QueryEscape(handle) + "&callback=" + url.QueryEscape(callback),
			"headers": map[string]any{},
			"body":    body,
		}},
		"time":    stamp(now),
		"service": "chain",
	}
}

// stamp: the host clock as the kernel's arrival stamp [sec, nsec].
func stamp(t time.Time) []any { return []any{t.Unix(), int64(t.Nanosecond())} }

// describe: the keys of an answer the host did not expect.
func describe(fs map[string]dagcbor.Raw) string {
	keys := make([]string, 0, len(fs))
	for k := range fs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return "{" + strings.Join(keys, ", ") + "}"
}
