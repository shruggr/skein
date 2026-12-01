//go:build linux

package wazero

import (
	"sync/atomic"
	"syscall"

	"github.com/tetratelabs/wazero/experimental"
)

// liveMaps counts the memories mapped by this allocator and not yet freed (tests read it).
var liveMaps atomic.Int64

// allocator: each linear memory reserved at its maximum (4 GiB for a memory that declares none)
// with mmap MAP_NORESERVE, so the OS commits pages only when touched and a memory.grow never copies
// (wazero's default grows a Go slice with append: copy + clear). If the reservation fails (strict
// overcommit, an address-space limit), that memory falls back to a Go slice: wazero does not accept
// a nil answer (internal/wasm/memory.go: it re-slices the answer at once).
func allocator() experimental.MemoryAllocator {
	return experimental.MemoryAllocatorFunc(func(capacity, max uint64) experimental.LinearMemory {
		b, err := syscall.Mmap(-1, 0, int(max), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON|syscall.MAP_NORESERVE)
		if err != nil {
			return &sliceMemory{}
		}
		liveMaps.Add(1)
		return &mmapMemory{b: b}
	})
}

type mmapMemory struct{ b []byte }

func (m *mmapMemory) Reallocate(size uint64) []byte {
	if size > uint64(len(m.b)) {
		return nil
	}
	return m.b[:size:size]
}

func (m *mmapMemory) Free() {
	if m.b != nil {
		_ = syscall.Munmap(m.b)
		m.b = nil
		liveMaps.Add(-1)
	}
}

// sliceMemory: the fallback, a Go slice grown by doubling.
type sliceMemory struct{ b []byte }

func (m *sliceMemory) Reallocate(size uint64) []byte {
	if size > uint64(cap(m.b)) {
		nb := make([]byte, size, 2*size)
		copy(nb, m.b)
		m.b = nb
	}
	m.b = m.b[:size]
	return m.b
}

func (m *sliceMemory) Free() { m.b = nil }
