// Package kernel drives skein's wasm kernel (kernel-zig/zig-out/web/skein-kernel.wasm) on
// wasmtime: the Go counterpart of kernel-zig/web/kernel.js (the shim: the kernel's three import
// namespaces, the app engine, the exports as methods) and of src/host/wasm-worker.ts (one
// instance's machine, its calls one at a time). plan-go-host.md I.3.
//
// The shim is kernel.js written again, call for call: the same imports answer the same way, the
// same exports are called in the same order (the import-call transcript, I.4 calls.bin, is the
// test), V8's texts are what the kernel is handed (trap.go, plan L.1). Fuel is the module's own
// count (the kernel's rewriter); wasmtime's fuel is off (plan B4). No memory, stack or time limit
// is set beyond wasmtime's defaults (David, Q8: not designed yet; plan L names where the engines
// can differ).
package kernel

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytecodealliance/wasmtime-go/v51"
)

// EngineOptions configures an Engine.
type EngineOptions struct {
	Cache string              // "" wasmtime's default disk cache; "off" none; else a cache config file
	Log   func(line string)   // the engine's own lines (nil: none)
	Trace func(ev TraceEvent) // nil in production; the import-call transcript (I.4) in tests
}

// Engine is one wasmtime Engine with the kernel compiled once, shared by every Instance (each in
// a wasmtime Store of its own; instances may run on different goroutines at once).
type Engine struct {
	o      EngineOptions
	eng    *wasmtime.Engine
	kernel *wasmtime.Module
	t0     time.Time

	mu   sync.Mutex
	apps map[[32]byte]*wasmtime.Module // compiled app modules by the SHA-256 of the bytes the kernel hands `compile` (plan B4)

	machines atomic.Int64 // TraceEvent.M: each Instance (and Replay) numbered in the order it is made, from 1

	// clock, when set (tests), gives machine m's now_ms readings; nil: monotonic ms since NewEngine.
	clock func(m int) func() float64
}

// NewEngine makes the wasmtime Engine (Cranelift, parallel compilation, the disk cache per
// o.Cache; wasmtime's fuel, epochs, threads and NaN canonicalisation off: plan B4) and compiles
// the kernel.
func NewEngine(kernelWasm []byte, o EngineOptions) (*Engine, error) {
	cfg := wasmtime.NewConfig()
	cfg.SetStrategy(wasmtime.StrategyCranelift)
	cfg.SetParallelCompilation(true)
	cfg.SetConsumeFuel(false)
	cfg.SetEpochInterruption(false)
	cfg.SetWasmThreads(false)
	cfg.SetCraneliftNanCanonicalization(false)
	switch o.Cache {
	case "":
		if err := cfg.CacheConfigLoadDefault(); err != nil {
			return nil, fmt.Errorf("kernel: wasmtime's cache: %w", err)
		}
	case "off":
	default:
		if err := cfg.CacheConfigLoad(o.Cache); err != nil {
			return nil, fmt.Errorf("kernel: wasmtime's cache %s: %w", o.Cache, err)
		}
	}
	eng := wasmtime.NewEngineWithConfig(cfg)
	t := time.Now()
	m, err := wasmtime.NewModule(eng, kernelWasm)
	if err != nil {
		eng.Close()
		return nil, fmt.Errorf("kernel: compiling the kernel: %w", err)
	}
	e := &Engine{o: o, eng: eng, kernel: m, t0: time.Now(), apps: map[[32]byte]*wasmtime.Module{}}
	e.log(fmt.Sprintf("kernel: compiled in %.1f ms", float64(time.Since(t).Microseconds())/1000))
	return e, nil
}

// Close releases the engine. Every Instance made by it must be closed first.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, m := range e.apps {
		m.Close()
	}
	e.apps = nil
	e.kernel.Close()
	e.eng.Close()
	return nil
}

func (e *Engine) log(line string) {
	if e.o.Log != nil {
		e.o.Log(line)
	}
}

// appModule compiles (or finds compiled) an app module; the error is wasmtime's.
func (e *Engine) appModule(b []byte, sum [32]byte) (*wasmtime.Module, error) {
	e.mu.Lock()
	m := e.apps[sum]
	e.mu.Unlock()
	if m != nil {
		return m, nil
	}
	m, err := wasmtime.NewModule(e.eng, b)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if had := e.apps[sum]; had != nil {
		m.Close()
		return had, nil
	}
	e.apps[sum] = m
	return m, nil
}

func (e *Engine) nowFor(m int) func() float64 {
	if e.clock != nil {
		if f := e.clock(m); f != nil {
			return f
		}
	}
	return func() float64 { return float64(time.Since(e.t0).Nanoseconds()) / 1e6 }
}

// Hooks are the host's side of one Instance.
type Hooks struct {
	Wallet func(req []byte) ([]byte, error) // the `wallet` request: dag-cbor bytes in/out (web.zig:203-220); nil → error
	Notify func(op string, v []byte)        // emit | answered | say | panic, in order, on the calling goroutine
}

// ErrDead: after a panic notice every call returns it.
var ErrDead = errors.New("kernel: the instance panicked")

// Open makes an Instance over s: skein_open(1) (the worker's `kernel.open(1)`).
func (e *Engine) Open(s Store, h Hooks) (*Instance, error) {
	i, err := e.newInstance(map[uint32]Store{1: s}, h)
	if err != nil {
		return nil, err
	}
	if err := i.open(1); err != nil {
		i.Close()
		return nil, err
	}
	return i, nil
}

// OpenChain makes the host chain's holder over s: skein_open_chain(1, network) (the worker's
// chain mode).
func (e *Engine) OpenChain(s Store, network string, h Hooks) (*Instance, error) {
	i, err := e.newInstance(map[uint32]Store{1: s}, h)
	if err != nil {
		return nil, err
	}
	if err := i.openChain(1, network); err != nil {
		i.Close()
		return nil, err
	}
	return i, nil
}

func sum256(b []byte) [32]byte { return sha256.Sum256(b) }
