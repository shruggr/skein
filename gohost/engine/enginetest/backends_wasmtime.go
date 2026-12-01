//go:build wasmtime

package enginetest

import (
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/wasmtime"
)

var extra = []Backend{{Name: "wasmtime", New: func() engine.Runtime { return wasmtime.New() }}}
