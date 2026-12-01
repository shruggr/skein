package storetest

import (
	"fmt"

	"github.com/shruggr/skein/host-go/store"
)

// Copy: every set of src into dst — each set's blocks and its pointers, one batch per set.
func Copy(dst, src store.Engine) error {
	sets, err := src.Sets()
	if err != nil {
		return err
	}
	for _, name := range sets {
		from, err := src.Set(name, true)
		if err != nil {
			return err
		}
		to, err := dst.Set(name, false)
		if err != nil {
			return err
		}
		pl, ok := from.(interface{ Pointers() (map[string][]byte, error) })
		if !ok {
			return fmt.Errorf("set %q cannot list its pointers", name)
		}
		ptrs, err := pl.Pointers()
		if err != nil {
			return err
		}
		if err := to.Begin(); err != nil {
			return err
		}
		if err := from.Entries(func(c, d []byte) error { return to.Put(c, d) }); err != nil {
			to.Rollback()
			return err
		}
		for n, c := range ptrs {
			if err := to.SetPointer(n, c); err != nil {
				to.Rollback()
				return err
			}
		}
		if err := to.Commit(); err != nil {
			return err
		}
	}
	return nil
}
