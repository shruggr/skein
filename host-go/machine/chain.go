package machine

// The host chain (#156) as the kernel answers it (kernel.ts:53, wasm-kernel.ts:226-231): calls on
// the chain holder's machine (OpenChain), or on an instance's for "chain".

// ChainTip: the host chain's record and tip; Added / Replaced as `headers` counts them (nil: absent).
type ChainTip struct {
	Root            []byte
	Height          int64
	Hash            string
	Added, Replaced *int64
}

// ChainTip: "chain" — the host chain as it stands (nil: empty).
func (m *Machine) ChainTip() (*ChainTip, error) {
	r, err := m.Call("chain", nil)
	if err != nil || r == nil {
		return nil, err
	}
	t := tipOf(r)
	return &t, nil
}

// ChainHeaders: "headers" — a run of raw headers (parents first) into the host chain; its record
// and tip after.
func (m *Machine) ChainHeaders(raws [][]byte) (ChainTip, error) {
	l := make([]any, len(raws))
	for i, b := range raws {
		if b == nil {
			b = []byte{}
		}
		l[i] = b
	}
	r, err := m.Call("headers", map[string]any{"raws": l})
	if err != nil {
		return ChainTip{}, err
	}
	return tipOf(r), nil
}

// ChainHolds: "chain-holds" — a header's height on the active line, by hash (display hex); false:
// not there.
func (m *Machine) ChainHolds(hash string) (int64, bool, error) {
	r, err := m.Call("chain-holds", map[string]any{"hash": hash})
	if err != nil {
		return 0, false, err
	}
	x, _ := r.(map[string]any)
	h, ok := x["height"]
	if !ok || h == nil {
		return 0, false, nil
	}
	return numOf(h, 0), true, nil
}

// ChainAt: "chain-at" — the active line's header at a height; ok false: none.
func (m *Machine) ChainAt(height int64) (height_ int64, hash string, raw []byte, ok bool, err error) {
	r, err := m.Call("chain-at", map[string]any{"height": height})
	if err != nil || r == nil {
		return 0, "", nil, false, err
	}
	x, _ := r.(map[string]any)
	raw, _ = x["raw"].([]byte)
	return numOf(x["height"], 0), strOf(x["hash"]), raw, true, nil
}

// tipOf: wasm-kernel.ts:243-246.
func tipOf(v any) ChainTip {
	x, _ := v.(map[string]any)
	t := ChainTip{Root: cidOf(x["root"]), Height: numOf(x["height"], 0), Hash: strOf(x["hash"])}
	if a, ok := x["added"]; ok && a != nil {
		n := numOf(a, 0)
		t.Added = &n
	}
	if a, ok := x["replaced"]; ok && a != nil {
		n := numOf(a, 0)
		t.Replaced = &n
	}
	return t
}
