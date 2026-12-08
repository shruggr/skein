package kernel

import (
	"errors"
	"fmt"

	"github.com/ipfs/go-cid"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Reply: a frame answer, {ok} | {error, rejected?, failed?} (wasm.zig reply, replyFailed).
type Reply struct {
	// OK: the `ok` value as the kernel encoded it (null included); nil when Error is set.
	OK dagcbor.Raw
	// Error: the frame's error text ("" when ok).
	Error string
	// Rejected: the log's rejection reason, when the error is one.
	Rejected string
	// Failed: a save failed (WP-K2): the kernel answers this until it is closed.
	Failed *Failed
	// Reads: the key reads this frame made of other sources (skein_store.source ids; a read across
	// more than one fact of another source is not one) and, in a CHECK, of the instance's own keys
	// (Range.Own), as the host served them, each once (design-agreed-2026-12-05 sections 2b, 2b-2): a
	// CHECK's are the conditions of its request's commit.
	Reads []store.Range
}

// Failed (WP-K2): Code FailedNotAppended — nothing of the write is in the log and the kernel writes
// nothing more: the same READY may be committed again on a fresh writer. Code FailedNotProcessed (format 16, design 2c) — a COMMIT's
// entry IS in the log (write 1 saved it, Entry its CID) and its processing (write 2) failed: it is
// recorded, never committed again; the next writer processes it.
type Failed struct {
	Code  string
	Entry []byte
}

const (
	FailedNotAppended  = "ERR_NOT_APPENDED"
	FailedNotProcessed = "ERR_NOT_PROCESSED"
)

// Value: OK decoded.
func (r Reply) Value() (any, error) {
	if r.OK == nil {
		return nil, fmt.Errorf("kernel: no ok value: %s", r.Error)
	}
	return dagcbor.Decode(r.OK)
}

func parseReply(b []byte) (Reply, error) {
	fs, err := dagcbor.Fields(b)
	if err != nil {
		return Reply{}, fmt.Errorf("a frame answer: %w", err)
	}
	var r Reply
	for k, raw := range fs {
		switch k {
		case "ok":
			r.OK = raw
		case "error", "rejected":
			v, err := dagcbor.Decode(raw)
			if err != nil {
				return Reply{}, err
			}
			s, _ := v.(string)
			if v != nil && s == "" {
				return Reply{}, fmt.Errorf("a frame answer's %s is not text", k)
			}
			if k == "error" {
				r.Error = s
			} else {
				r.Rejected = s
			}
		case "failed":
			m, err := dagcbor.Map(raw)
			if err != nil {
				return Reply{}, err
			}
			code, _ := m["code"].(string)
			if code == "" {
				return Reply{}, errors.New("a frame answer's failed has no code")
			}
			r.Failed = &Failed{Code: code}
			if e, ok := m["entry"]; ok {
				c, ok := e.(cid.Cid)
				if !ok {
					return Reply{}, errors.New("a frame answer's failed entry is not a CID")
				}
				r.Failed.Entry = c.Bytes()
			}
		default:
			return Reply{}, fmt.Errorf("a frame answer with the field %q", k)
		}
	}
	if r.OK == nil && r.Error == "" {
		return Reply{}, errors.New("a frame answer with neither ok nor error")
	}
	return r, nil
}
