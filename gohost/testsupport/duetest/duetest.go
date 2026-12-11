// Package duetest walks an instance's due threads as the host's due service would be told them
// (kernel-app stage 3; gohost/due), for tests that run a pool without the host's tool.
package duetest

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/pool"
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
		if err := p.View(ctx, h, func(c *pool.Call) error {
			r, err := c.Op("events", map[string]any{"prefix": due.ThreadFacts})
			if err != nil {
				return err
			}
			if r.Error != "" {
				return errors.New(r.Error)
			}
			v, err := dagcbor.Decode(r.OK)
			if err != nil {
				return err
			}
			for _, x := range v.([]any) {
				m := x.(map[string]any)
				ver := m["version"].(map[string]any)
				tick, i := toInt(ver["tick"]), toInt(ver["i"])
				if tick > *seen {
					rs = append(rs, row{tick, i, m["name"].(string)})
				}
			}
			return nil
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

func toInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case uint64:
		return int64(n)
	case int:
		return int64(n)
	}
	return 0
}
