package pool

import (
	"github.com/shruggr/skein/gohost/store"
)

// The one read of another source (skein_store.source), as the pool serves it.

// source: Peers.Source — a view of the committed state of the chain area (store.ChainSource); nil
// for any other name: no instance reads another (an instance's facts reach a subscriber only as
// deliveries, gohost/follow).
func (p *Pool) source(name string) (store.View, error) {
	if name != store.ChainSource {
		return nil, nil
	}
	return p.cfg.Store.ChainView()
}
