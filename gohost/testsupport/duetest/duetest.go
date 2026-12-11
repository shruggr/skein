// Package duetest walks an instance's due threads as the host's due service would be told them
// (kernel-app stage 3; gohost/due), for tests that run a pool without the host's tool.
package duetest

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

// Walk: every `kernel/thread/<T>` fact of h with a tick after *seen, in version order, one Pool.Due
// for T each (as the due service makes them, one per told fact), until no new fact is stated; *seen
// moved to the last tick told. An error: the first that failed (what is after it is not told).
func Walk(ctx context.Context, p *pool.Pool, h string, seen *int64) error {
	for {
		type row struct {
			tick, i int64
			name    string
		}
		var rs []row
		if err := p.View(ctx, h, func(v store.View) error {
			fs, err := store.Under(v, due.ThreadFacts)
			for _, f := range fs {
				if f.Tick > *seen {
					rs = append(rs, row{f.Tick, f.I, f.Name})
				}
			}
			return err
		}); err != nil {
			return err
		}
		if len(rs) == 0 {
			return nil
		}
		sort.Slice(rs, func(a, b int) bool {
			return rs[a].tick < rs[b].tick || (rs[a].tick == rs[b].tick && rs[a].i < rs[b].i)
		})
		for _, r := range rs {
			th, err := cid.Decode(strings.TrimPrefix(r.name, due.ThreadFacts))
			if err != nil {
				return err
			}
			if _, err := p.Due(ctx, h, th, time.Now()); err != nil {
				return err
			}
		}
		*seen = rs[len(rs)-1].tick
	}
}
