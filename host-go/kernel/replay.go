package kernel

// Replay: skein_replay(src as store 1 read-only, dst as store 2); the caller has copied src's raw
// (codec 0x55) blocks into dst first, as kernel.js replayInto does. Returns the JSON report.
// (kernel.js `replay(src, dst)`: a fresh kernel instance over the two stores, no host.)
func (e *Engine) Replay(src, dst Store) ([]byte, error) {
	i, err := e.newInstance(map[uint32]Store{1: src, 2: dst}, Hooks{})
	if err != nil {
		return nil, err
	}
	defer i.Close()
	r, t := i.xcall(i.st, "skein_replay", i.x.replay, 1, 2)
	if t == nil {
		r, t = i.check(i.st, r)
	}
	if t != nil {
		return nil, t
	}
	out, t := i.result(i.st, r)
	if t != nil {
		return nil, t
	}
	return []byte(decodeUTF8(out)), nil
}
