// Package enginetest is the conformance suite every engine backend runs, the list of backends this
// build has, and the trap modules both this suite and the kernel's tests use.
package enginetest

import (
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/wazero"
)

// Backend is one engine backend a test runs on.
type Backend struct {
	Name string
	New  func() engine.Runtime
}

// Backends: wazero (mmap memory on linux) always; wasmtime when built with the tag `wasmtime`
// (backends_wasmtime.go). The same tests run on each.
func Backends() []Backend {
	return append([]Backend{{Name: "wazero", New: func() engine.Runtime { return wazero.New(wazero.Options{}) }}}, extra...)
}
