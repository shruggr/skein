package overlaysync

import "fmt"

// tail: the peer's unmined tail (sync.ts:357-371) — each txid we do not hold fetched as an announced
// one from that peer, one at a time in its order (admission order: parents first).
func (s *Sync) tail(handle, app, topic, peer string) error {
	frame, err := tailFrame(topic)
	if err != nil {
		return err
	}
	t, err := s.ask(handle, peer, "tail", topic, frame)
	if err != nil {
		return err
	}
	var txids []string
	if l, ok := prop(t, "txids").([]any); ok {
		for _, x := range l {
			if v, ok := x.(string); ok && isHex64(v) {
				txids = append(txids, v)
			}
		}
	}
	asked := 0
	for _, txid := range txids {
		if s.isStopped() {
			return nil
		}
		s.mu.Lock()
		_, known := s.announced[handle+" "+txid]
		s.mu.Unlock()
		if !known && s.holds(handle, app, txid) {
			continue
		}
		asked++
		if w := s.announce(handle, app, topic, txid, peer); w != nil {
			w()
		}
	}
	if asked > 0 {
		s.say(handle, fmt.Sprintf("%s: %s's tail: %d unmined, %d asked", topic, peer, len(txids), asked))
	}
	return nil
}
