package store

import (
	"fmt"
	"strings"

	"github.com/shruggr/skein/host-go/store/pebble"
	"github.com/shruggr/skein/host-go/store/sqlite"
)

// Open: "sqlite:<file>" | "pebble:<dir>" | "mem:" (tests).
func Open(spec string) (Engine, error) {
	kind, arg, ok := strings.Cut(spec, ":")
	if !ok {
		return nil, fmt.Errorf("store %q: an engine is sqlite:<file>, pebble:<dir> or mem:", spec)
	}
	switch kind {
	case "mem":
		if arg != "" {
			return nil, fmt.Errorf("store %q: mem: takes nothing after the colon", spec)
		}
		return newMem(), nil
	case "sqlite":
		if arg == "" {
			return nil, fmt.Errorf("store %q: sqlite:<file>", spec)
		}
		e, err := sqlite.Open(arg)
		if err != nil {
			return nil, err
		}
		return adapter[*sqlite.Set]{set: e.Set, sets: e.Sets, close: e.Close}, nil
	case "pebble":
		if arg == "" {
			return nil, fmt.Errorf("store %q: pebble:<dir>", spec)
		}
		e, err := pebble.Open(arg)
		if err != nil {
			return nil, err
		}
		return adapter[*pebble.Set]{set: e.Set, sets: e.Sets, close: e.Close}, nil
	}
	return nil, fmt.Errorf("store %q: no engine %q (sqlite, pebble, mem)", spec, kind)
}

// adapter: an engine package's Engine as this package's. The engine packages do not import this one
// (it imports them, for Open); their sets satisfy Set structurally, only Engine.Set's result type
// needs this.
type adapter[S Set] struct {
	set   func(name string, readOnly bool) (S, error)
	sets  func() ([]string, error)
	close func() error
}

func (a adapter[S]) Set(name string, readOnly bool) (Set, error) {
	s, err := a.set(name, readOnly)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (a adapter[S]) Sets() ([]string, error) { return a.sets() }

func (a adapter[S]) Close() error { return a.close() }
