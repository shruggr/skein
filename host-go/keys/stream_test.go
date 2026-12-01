package keys

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
)

// seedStream is fixtures/pin-random.ts's stream: SHA-256(seed ‖ u64be(i)) for i = 0, 1, …,
// consumed in order. The tests give it where the Node side drew from the pinned
// globalThis.crypto.getRandomValues.
type seedStream struct {
	seed    []byte
	counter uint64
	pool    []byte
}

func newSeedStream(seed string) io.Reader { return &seedStream{seed: []byte(seed)} }

func (s *seedStream) Read(p []byte) (int, error) {
	for len(s.pool) < len(p) {
		var c [8]byte
		binary.BigEndian.PutUint64(c[:], s.counter)
		s.counter++
		h := sha256.Sum256(append(append([]byte{}, s.seed...), c[:]...))
		s.pool = append(s.pool, h[:]...)
	}
	n := copy(p, s.pool)
	s.pool = s.pool[n:]
	return n, nil
}

// fixedReader yields b, then the stream of nothing.
type fixedReader struct{ b []byte }

func (f *fixedReader) Read(p []byte) (int, error) {
	if len(f.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, f.b)
	f.b = f.b[n:]
	return n, nil
}

func sha256hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
