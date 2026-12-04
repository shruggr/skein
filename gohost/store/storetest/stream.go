package storetest

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"

	"github.com/shruggr/skein/gohost/store"
)

// A stream of commits in the kernel's PATTERN (index.zig writeState, scheduler.zig commit), without
// its formats: each step puts its content blocks and its entry block straight to the store
// (unsynced), then SAVE 1 — one batch with the entry's state record and the `state` pointer moved
// from the previous state — then the step's processed block (straight), then SAVE 2 — one batch
// with the processed state record and the pointer moved again. Every block is raw bytes under a
// CIDv1 raw-codec sha2-256 CID, so a reader checks each one against its CID.
//
//	entry     'E' ‖ n u64 ‖ prev (u8 len ‖ cid) ‖ count u8 ‖ content cids (36 bytes each)
//	state 1   'S' ‖ '1' ‖ entry cid ‖ cursor u64 (= n: the entry is not processed)
//	processed 'P' ‖ n u64 ‖ entry cid ‖ random bytes
//	state 2   'S' ‖ '2' ‖ entry cid ‖ cursor u64 (= n+1) ‖ processed cid

// RawCID: the binary CIDv1 (raw codec 0x55, sha2-256) of b.
func RawCID(b []byte) []byte {
	d := sha256.Sum256(b)
	return append([]byte{0x01, 0x55, 0x12, 0x20}, d[:]...)
}

const cidLen = 36

// Pointer is the pointer the stream moves (an instance's: the log's tip).
const Pointer = "log"

// At: the stream's pointer as the view's snapshot holds it (nil: none).
func At(v store.View) ([]byte, error) {
	p, ok, err := v.Pointer(Pointer)
	if err != nil || !ok {
		return nil, err
	}
	return p, nil
}

// Stream: one set's stream in one process.
type Stream struct {
	S     store.Store
	n     uint64 // the next entry's number
	tip   []byte // the last entry's CID
	State []byte // the pointer as this stream last moved it (nil: none)
	rng   *rand.Rand
}

func u64(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func (w *Stream) put(b []byte) ([]byte, error) {
	c := RawCID(b)
	return c, w.S.Put(c, b)
}

func (w *Stream) randBytes(min, spread int) []byte {
	b := make([]byte, min+w.rng.IntN(spread))
	for i := range b {
		b[i] = byte(w.rng.Uint32())
	}
	return b
}

// NewStream continues the stream set s holds (r reads it: a view of the same set, or s itself).
// A state left after save 1 is completed (its save 2) first.
func NewStream(s store.Store, r store.Store, seed uint64) (*Stream, error) {
	w := &Stream{S: s, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
	p, ok, err := r.Pointer(Pointer)
	if err != nil || !ok {
		return w, err
	}
	st, err := Verify(r, p)
	if err != nil {
		return nil, fmt.Errorf("resume: %w", err)
	}
	w.State, w.tip, w.n = p, st.Entry, st.N+1
	if st.Kind == '1' {
		if _, err := w.Save2(st.N); err != nil {
			return nil, err
		}
	}
	return w, nil
}

// Prepare: the next step's content and entry, put straight; the entry's CID and number.
func (w *Stream) Prepare() (entry []byte, n uint64, err error) {
	var content [][]byte
	for k := 0; k < 1+w.rng.IntN(6); k++ {
		c, err := w.put(w.randBytes(64, 16<<10))
		if err != nil {
			return nil, 0, err
		}
		content = append(content, c)
	}
	e := append([]byte{'E'}, u64(w.n)...)
	e = append(e, byte(len(w.tip)))
	e = append(e, w.tip...)
	e = append(e, byte(len(content)))
	for _, c := range content {
		e = append(e, c...)
	}
	ec, err := w.put(e)
	if err != nil {
		return nil, 0, err
	}
	n = w.n
	w.tip, w.n = ec, w.n+1
	return ec, n, nil
}

// State1 / State2: the state record bytes.
func state1(entry []byte, n uint64) []byte {
	return append(append([]byte{'S', '1'}, entry...), u64(n)...)
}

func state2(entry []byte, n uint64, processed []byte) []byte {
	return append(append(append([]byte{'S', '2'}, entry...), u64(n+1)...), processed...)
}

// commit: one save — the state record and the pointer moved from w.State, in one batch.
func (w *Stream) commit(rec []byte) ([]byte, error) {
	if err := w.S.Begin(); err != nil {
		return nil, err
	}
	sc := RawCID(rec)
	if err := w.S.Put(sc, rec); err != nil {
		w.S.Rollback()
		return nil, err
	}
	if err := w.S.SetPointer(Pointer, sc, w.State); err != nil {
		w.S.Rollback()
		return nil, err
	}
	if err := w.S.Commit(); err != nil {
		return nil, err
	}
	w.State = sc
	return sc, nil
}

// Save1Record / Save2: the two saves of entry n (Prepare first).
func (w *Stream) Save1Record() []byte { return state1(w.tip, w.n-1) }

func (w *Stream) Save1() ([]byte, error) { return w.commit(w.Save1Record()) }

// Prepare2: the processed block of entry n, put straight; the processed state record to commit.
func (w *Stream) Prepare2(n uint64) ([]byte, error) {
	pb := append(append(append([]byte{'P'}, u64(n)...), w.tip...), w.randBytes(16, 256)...)
	pc, err := w.put(pb)
	if err != nil {
		return nil, err
	}
	return state2(w.tip, n, pc), nil
}

// Commit: one save of a state record (Save1Record or Prepare2's).
func (w *Stream) Commit(rec []byte) ([]byte, error) { return w.commit(rec) }

// Save2: Prepare2, then its save.
func (w *Stream) Save2(n uint64) ([]byte, error) {
	rec, err := w.Prepare2(n)
	if err != nil {
		return nil, err
	}
	return w.commit(rec)
}

// Step: one full step (both saves).
func (w *Stream) Step() error {
	_, n, err := w.Prepare()
	if err != nil {
		return err
	}
	if _, err := w.Save1(); err != nil {
		return err
	}
	_, err = w.Save2(n)
	return err
}

// Verified: what a state pointer reaches.
type Verified struct {
	Kind  byte   // '1' or '2'
	Entry []byte // the tip entry
	N     uint64 // its number
}

func getChecked(r store.Store, c []byte) ([]byte, error) {
	b, ok, err := r.Get(c)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%x: absent", c)
	}
	if !bytes.Equal(RawCID(b), c) {
		return nil, fmt.Errorf("%x: the stored bytes do not hash to the CID", c)
	}
	return b, nil
}

// Verify: everything state p reaches is present and hashes to its CID — the state record, the
// processed block, every entry back to 0 with its content, the prev links and numbers.
func Verify(r store.Store, p []byte) (Verified, error) {
	var v Verified
	s, err := getChecked(r, p)
	if err != nil {
		return v, fmt.Errorf("the state record: %w", err)
	}
	if len(s) < 2+cidLen+8 || s[0] != 'S' || (s[1] != '1' && s[1] != '2') {
		return v, errors.New("the state record is malformed")
	}
	v.Kind, v.Entry = s[1], s[2:2+cidLen]
	cursor := binary.BigEndian.Uint64(s[2+cidLen:])
	if v.Kind == '2' {
		if len(s) != 2+cidLen+8+cidLen {
			return v, errors.New("state 2 is malformed")
		}
		pb, err := getChecked(r, s[2+cidLen+8:])
		if err != nil {
			return v, fmt.Errorf("the processed block: %w", err)
		}
		if pb[0] != 'P' || !bytes.Equal(pb[9:9+cidLen], v.Entry) {
			return v, errors.New("the processed block names another entry")
		}
	}
	c, first := v.Entry, true
	for {
		e, err := getChecked(r, c)
		if err != nil {
			return v, fmt.Errorf("an entry: %w", err)
		}
		if e[0] != 'E' {
			return v, errors.New("an entry is malformed")
		}
		n := binary.BigEndian.Uint64(e[1:9])
		if first {
			v.N, first = n, false
			want := n
			if v.Kind == '2' {
				want = n + 1
			}
			if cursor != want {
				return v, fmt.Errorf("state %c of entry %d has cursor %d", v.Kind, n, cursor)
			}
		}
		pl := int(e[9])
		prev := e[10 : 10+pl]
		k := int(e[10+pl])
		for j := 0; j < k; j++ {
			off := 11 + pl + j*cidLen
			if _, err := getChecked(r, e[off:off+cidLen]); err != nil {
				return v, fmt.Errorf("entry %d content: %w", n, err)
			}
		}
		if n == 0 {
			if pl != 0 {
				return v, errors.New("entry 0 has a prev")
			}
			return v, nil
		}
		if pl != cidLen {
			return v, fmt.Errorf("entry %d has no prev", n)
		}
		pe, err := getChecked(r, prev)
		if err != nil {
			return v, fmt.Errorf("entry %d prev: %w", n, err)
		}
		if binary.BigEndian.Uint64(pe[1:9]) != n-1 {
			return v, fmt.Errorf("entry %d's prev is not entry %d", n, n-1)
		}
		c = prev
	}
}
