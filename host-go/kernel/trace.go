package kernel

// TraceEvent is one record of the import-call transcript (plan I.4 calls.bin): an import the
// kernel called (Ns skein_store | skein_engine | skein_peer) or an export the shim called (Ns
// "export"), emitted when it returns (so a call's nested calls come first), in order, from every
// Instance of the Engine. fixtures/calls.ts writes the same records from kernel.js on V8.
type TraceEvent struct {
	M    int     // the machine: the Engine's instances (and replays) numbered in the order made, from 1
	Ns   string  // skein_store | skein_engine | skein_peer | export
	Fn   string  // the import's or export's name
	Args []int64 // its arguments as integers (now_ms: none)
	In   []byte  // the bytes it read from kernel memory (compile: the module bytes' SHA-256, then the descriptor); nil: none
	Out  []byte  // the bytes it wrote into kernel memory; nil: none
	Ret  *int64  // what it returned; nil: nothing (no result, a throw, or now_ms)
}

// The In bytes each import reads from kernel memory before it runs (calls.ts INS), and where its
// Out bytes are written (calls.ts OUTS); skein_host_call's In are the argument slots it was given
// and its Out the result slot after a 0 (calls.ts traceExports).

func (i *Instance) tracing() bool { return i.e.o.Trace != nil }

func (i *Instance) ev(ns, fn string, args ...int64) *TraceEvent {
	if i.e.o.Trace == nil {
		return nil
	}
	return &TraceEvent{M: i.m, Ns: ns, Fn: fn, Args: args}
}

func (i *Instance) emit(ev *TraceEvent) {
	if ev != nil {
		i.e.o.Trace(*ev)
	}
}

func ret(v int64) *int64 { return &v }

func clone(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func cat(bs ...[]byte) []byte {
	n := 0
	for _, b := range bs {
		n += len(b)
	}
	out := make([]byte, 0, n)
	for _, b := range bs {
		out = append(out, b...)
	}
	return out
}
