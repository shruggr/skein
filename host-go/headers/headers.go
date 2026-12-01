// Package headers is the host's header interface ([D] STATUS.md:141-149, David 2026-11-14): a source
// supplies RAW HEADERS ONLY, into the host's one intake; the instance's own wasm chain code validates
// each header and computes the longest chain — the host never trusts a source's verdict. Two fillings:
// REMOTE (an external chaintracks as the source: Remote, here) and EMBEDDED (being on libp2p
// ourselves: the Teranode block topic on our own node and the hub crawl, teranode.ts — GH8's, not
// here).
package headers

import (
	"context"

	"github.com/shruggr/skein/host-go/machine"
)

// Intake is the host's one header intake (*host.Host satisfies it): a run of raw headers, parents
// first, at the height of its first (Router.takeHeaders); a header's height by its hash (display hex),
// when known; the host chain's tip (nil: empty).
type Intake interface {
	TakeHeaders(raws [][]byte, at int64) error
	FindHeader(hash string) (int64, bool, error)
	HostTip() (*machine.ChainTip, error)
}

// Source is one filling of the header interface. Start: the history fill awaited (where the source
// has one), then the stream connected (not awaited). Stop: the stream closed, the header being taken
// finished.
type Source interface {
	Start(ctx context.Context) error
	Stop() error
}
