//go:build !linux

package wazero

import (
	"sync/atomic"

	"github.com/tetratelabs/wazero/experimental"
)

var liveMaps atomic.Int64

// allocator: none off linux — wazero's own (Go slices). macOS and windows allocators are the
// distribution step's (step1-plan G).
func allocator() experimental.MemoryAllocator { return nil }
