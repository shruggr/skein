package keys

import (
	"container/list"
	"sync"
)

// cache keeps up to max built wallets by handle, dropping the least recently used. Dropping one is
// always safe: a wallet is a pure function of (master, handle) and holds no state, so a rebuilt one
// answers exactly as the dropped one did. A wallet is built outside the lock; two builds racing for
// one handle make identical wallets and one is kept.
type cache struct {
	mu  sync.Mutex
	max int
	ll  *list.List // front: most recently used; values *item
	m   map[string]*list.Element
}

type item struct {
	handle string
	e      *entry
}

func newCache(max int) *cache {
	return &cache{max: max, ll: list.New(), m: map[string]*list.Element{}}
}

func (c *cache) get(handle string) *entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.m[handle]; el != nil {
		c.ll.MoveToFront(el)
		return el.Value.(*item).e
	}
	return nil
}

// put keeps e for handle (or the one already kept, if another build got there first) and returns it.
func (c *cache) put(handle string, e *entry) *entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.m[handle]; el != nil {
		c.ll.MoveToFront(el)
		return el.Value.(*item).e
	}
	c.m[handle] = c.ll.PushFront(&item{handle: handle, e: e})
	for c.ll.Len() > c.max {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.m, old.Value.(*item).handle)
	}
	return e
}

func (c *cache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}
