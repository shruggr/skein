package wazero_test

import (
	"runtime"
	"testing"

	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/engine/wazero"
)

// wazero's own allocator passes the same suite.
func TestDefaultMemory(t *testing.T) {
	enginetest.Run(t, enginetest.Backend{Name: "wazero-default-memory", New: func() engine.Runtime { return wazero.New(wazero.Options{DefaultMemory: true}) }})
}

// Every closed instance gives its mapping back.
func TestMappingsFreed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the mmap allocator is linux only")
	}
	rt := wazero.New(wazero.Options{})
	defer rt.Close()
	h, err := rt.Hosts(enginetest.TrapHosts())
	if err != nil {
		t.Fatal(err)
	}
	m, err := rt.Compile(enginetest.MemoryModule(257, false))
	if err != nil {
		t.Fatal(err)
	}
	before := wazero.LiveMappings()
	for i := 0; i < 200; i++ {
		in, err := m.Instantiate(h, nil)
		if err != nil {
			t.Fatal(err)
		}
		if wazero.LiveMappings() != before+1 {
			t.Fatalf("live %d", wazero.LiveMappings())
		}
		if _, err := in.Call("_start"); err != nil {
			t.Fatal(err)
		}
		in.Close()
	}
	if wazero.LiveMappings() != before {
		t.Fatalf("live %d, want %d", wazero.LiveMappings(), before)
	}
}
