package pool

import (
	"github.com/shruggr/skein/gohost/store"
)

// The one read of another source (skein_store.source), as the pool serves it.

// source: Peers.Source — a view of the committed state of the chain (store.ChainSource) or
// of an instance by its handle; nil when no instance has that handle (no settled step: store.Made).
func (p *Pool) source(name string) (store.View, error) {
	v, err := store.Source(p.cfg.Store, name)
	if err != nil {
		return nil, err
	}
	if name == store.ChainSource {
		return v, nil
	}
	if ok, err := store.Made(v); err != nil || !ok {
		v.Close()
		return nil, err
	}
	return v, nil
}
