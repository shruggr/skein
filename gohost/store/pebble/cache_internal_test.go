package pebble

import (
	"bytes"
	"context"
	"crypto/rand"
	"path/filepath"
	"testing"
)

// CacheSize reaches Pebble: after 24 MiB of blocks are flushed to tables and read back, Pebble's
// block cache holds more than its 8 MB default only when the option asked for more; 0 keeps the
// default.
//
// The tables are compacted to rest before the reads. Pebble drops a table's cached blocks when a
// compaction deletes that table, so a compaction that ends during the reads empties part of the
// cache: read once at the end, the size was then anywhere from 3 to 23 MiB.
func TestCacheSize(t *testing.T) {
	held := func(size int64) int64 {
		e, err := Open(filepath.Join(t.TempDir(), "db"), Options{Node: "node", CacheSize: size})
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		w, err := e.Writer("a")
		if err != nil {
			t.Fatal(err)
		}
		var keys [][]byte
		for i := 0; i < 6144; i++ {
			k := make([]byte, 36)
			v := make([]byte, 4096)
			rand.Read(k)
			rand.Read(v)
			if err := w.Put(k, v); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
		}
		if err := e.db.Flush(); err != nil {
			t.Fatal(err)
		}
		if err := e.db.Compact(context.Background(), []byte{0}, bytes.Repeat([]byte{0xff}, 64), false); err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if _, ok, err := w.Get(k); err != nil || !ok {
				t.Fatalf("get: %v %v", ok, err)
			}
		}
		return e.db.Metrics().BlockCache.Size
	}
	if got := held(0); got > 8<<20 {
		t.Fatalf("the default cache holds %d bytes, more than 8 MB", got)
	}
	if got := held(64 << 20); got <= 8<<20 {
		t.Fatalf("a 64 MiB cache holds %d bytes, no more than the default", got)
	}
}
