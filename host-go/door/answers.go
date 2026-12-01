package door

import (
	"container/list"
	"context"
	"sync"

	"github.com/shruggr/skein/host-go/machine"
)

// earlyKept: the notices kept that came before their wait (door.ts:84).
const earlyKept = 256

// Answers are the `answered` notices by entry (door.ts:75-114): a COMMIT that came back "waiting"
// waits here for its thread's answer; a notice that comes before its wait is kept (the last 256).
// Safe for concurrent use (the notices come on the machine's goroutine, the waits on the
// carriers').
type Answers struct {
	mu      sync.Mutex
	waiting map[string][]chan machine.Answered
	early   map[string]*list.Element // of earlyItem, in the order first kept
	order   list.List
}

type earlyItem struct {
	k string
	a machine.Answered
}

// Notice: an `answered` notice — to every wait on its entry, else kept.
func (s *Answers) Notice(n machine.Answered) {
	k := string(n.Entry)
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.waiting[k]
	if len(w) == 0 {
		if s.early == nil {
			s.early = map[string]*list.Element{}
		}
		if el, ok := s.early[k]; ok {
			el.Value = earlyItem{k, n} // a Map's set keeps the key's place
		} else {
			s.early[k] = s.order.PushBack(earlyItem{k, n})
		}
		for len(s.early) > earlyKept {
			el := s.order.Front()
			s.order.Remove(el)
			delete(s.early, el.Value.(earlyItem).k)
		}
		return
	}
	delete(s.waiting, k)
	for _, ch := range w {
		ch <- n
	}
}

// Wait: the entry's answer, or false when ctx is done or stop is closed first.
func (s *Answers) Wait(ctx context.Context, entry []byte, stop <-chan struct{}) (machine.Answered, bool) {
	k := string(entry)
	s.mu.Lock()
	if el, ok := s.early[k]; ok {
		s.order.Remove(el)
		delete(s.early, k)
		s.mu.Unlock()
		return el.Value.(earlyItem).a, true
	}
	ch := make(chan machine.Answered, 1)
	if s.waiting == nil {
		s.waiting = map[string][]chan machine.Answered{}
	}
	s.waiting[k] = append(s.waiting[k], ch)
	s.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() == nil {
		select {
		case a := <-ch:
			return a, true
		case <-ctx.Done():
		case <-stop:
		}
	}
	// Ended: off the list (an answer that came meanwhile is taken).
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case a := <-ch:
		return a, true
	default:
	}
	list := s.waiting[k]
	for i, c := range list {
		if c == ch {
			list = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(s.waiting, k)
	} else {
		s.waiting[k] = list
	}
	return machine.Answered{}, false
}
