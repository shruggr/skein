package keys

import (
	"container/list"
	"sync"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// cache keeps up to max derived instance keys by handle, dropping the least recently used. Dropping
// one is always safe: a key is a pure function of (master, handle), so a derived again one is the
// dropped one. A key is derived outside the lock; two derivations racing for one handle make
// identical keys and one is kept.
type cache struct {
	mu  sync.Mutex
	max int
	ll  *list.List // front: most recently used; values *item
	m   map[string]*list.Element
}

type item struct {
	handle string
	e      *ec.PrivateKey
}

func newCache(max int) *cache {
	return &cache{max: max, ll: list.New(), m: map[string]*list.Element{}}
}

func (c *cache) get(handle string) *ec.PrivateKey {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.m[handle]; el != nil {
		c.ll.MoveToFront(el)
		return el.Value.(*item).e
	}
	return nil
}

// put keeps e for handle (or the one already kept, if another build got there first) and returns it.
func (c *cache) put(handle string, e *ec.PrivateKey) *ec.PrivateKey {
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
