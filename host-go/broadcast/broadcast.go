// Package broadcast is the host's broadcaster ([D] plan-go-host-answers.md Q3, David: "We can probably do
// this the same way as 1sat-stack, where it's an interface we can embed or have remote. If we need to
// start with 1, remote is probably the right answer."): ONE interface, Broadcaster, with a filling
// chosen by Config.Mode — 1sat-stack's shape (cmd/server/config.go: a mode, one constructor). The
// REMOTE filling is built (arc.ts:85-583 ported: one Arcade per host); "embedded" is refused with a
// text until it exists.
//
// What any filling does (arc.ts:1-76): an instance's broadcast event (kernel `emit`, handed over once the
// step is committed) is queued durably in host.db and posted; Arcade's statuses come back — only a
// REJECTED (the transaction invalid) and a proof (a merkle path) reach the instances that hold the
// transaction (David 2026-11-11: "The only statuses which are fed back into open exchange instances
// should be rejected or mined"): a proof as the unsigned event {kind: "proof", ...} (Hooks.Admit →
// host.OfferProof), a REJECTED as the status SERVICE's own signed request to the chain app's rejected row
// (Hooks.Status → host.StatusRequest; the status service has its own key, [D] Q5). Every other status is
// the host's: recorded in host.db `status_seen`, logged. A requester's answer carrying a signed
// transaction is held until this host's broadcast of it is taken or refused (Taken; rule 10): in memory,
// never timed out.
package broadcast

import (
	"context"
	"errors"
	"fmt"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
)

// Broadcaster is the one interface (satisfies host.Broadcaster).
//
//   - Enqueue: a broadcast event from handle — the transaction's bytes and, when the event carried it, its
//     BEEF (nil: none). Queued durably and posted; the txid, queued false when nothing was queued (arc.ts:455-468).
//   - Taken: until this host's broadcast of txid is taken (taken true) or refused as invalid (taken false,
//     reason); a status already seen answers at once; ok false when ctx is done first (:342-364).
//   - Callback: the webhook (POST /arc/callback), the host token as bearer (:566-574).
//   - Start: the status subscription opened (resumed after the last event id taken) and the queue taken up
//     where it was; Stop: the posts under way finished, the subscription closed.
//   - Idle: until the posts under way, and the routing of their answers, are done; Busy: whether one is.
type Broadcaster interface {
	Enqueue(handle string, tx, beef []byte) (txid string, queued bool)
	Taken(ctx context.Context, txid string) (taken bool, reason string, ok bool)
	Callback(headers map[string]string, body []byte) door.HTTPAnswer
	Start() error
	Stop() error
	Idle(ctx context.Context) error
	Busy() bool
}

// Hooks: what the broadcaster asks of the host (router.ts:354-363).
//
//   - Admit: a proof event into handle (host.OfferProof: unsigned, self-validating; an early one kept by the host).
//   - Status: a REJECTED's status body to handle (host.StatusRequest: the status service's signed request).
//   - Holders: the instances holding the unsettled transaction txid (the host's holder map; no kernel started).
//   - Log: a line on source's log (an instance's handle, or "router").
type Hooks struct {
	Admit   func(handle string, proof map[string]any) error
	Status  func(handle string, body map[string]any) error
	Holders func(txid string) []string
	Log     func(source, line string)
}

// Store is the broadcaster's durable state (*hostdb.DB satisfies it: instances.ts's arc tables
// stream_cursor, status_seen, broadcast_queue).
type Store interface {
	Cursor(stream string) (string, bool, error)
	SetCursor(stream, id string) error
	MarkStatus(txid, status string) (bool, error)
	HasStatus(txid, status string) (bool, error)
	StatusesOf(txid string) ([]string, error)
	QueueBroadcast(txid string, body []byte, instance string, now int64) error
	DueBroadcasts(now int64) ([]hostdb.Queued, error)
	NextBroadcastAt() (int64, bool, error)
	RetryBroadcast(txid string, next int64, err string) error
	UnqueueBroadcast(txid string) error
}

var _ Store = (*hostdb.DB)(nil)

// ErrNotBuilt: a filling this host does not carry yet.
var ErrNotBuilt = errors.New("not built")

// Open: the broadcaster Config.Mode names — "" or "remote": Arcade over HTTP (remote.go); "embedded":
// refused (not built yet).
func Open(c Config, s Store, h Hooks) (Broadcaster, error) {
	switch c.Mode {
	case "", "remote":
		return openRemote(c, s, h)
	case "embedded":
		return nil, fmt.Errorf("the embedded broadcaster: %w in this host (only the remote one, an Arcade, is)", ErrNotBuilt)
	}
	return nil, fmt.Errorf("broadcaster mode %q: not one of remote, embedded", c.Mode)
}
