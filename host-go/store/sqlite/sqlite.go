// Package sqlite is the SQLite engine ("sqlite:<file>"): one database file per host, the Node host's
// layout exactly (src/host/store-sqlite.ts), so a Node-written home opens here unchanged:
//
//	blocks(cid BLOB PRIMARY KEY, bytes BLOB)           each block once for the host
//	members("set" TEXT, cid BLOB, PRIMARY KEY(set, cid)) what each set holds
//	pointers("set" TEXT, name TEXT, cid BLOB, PRIMARY KEY(set, name))
//
// Durability (David, 2026-11-30: never point at data that was not saved; lose at most the last
// operation): WAL, synchronous=NORMAL for every write, except a transaction that moves a pointer,
// which runs with synchronous=FULL — its commit fsyncs the WAL, and with it every frame before it
// (the blocks the kernel put straight to the store before its state batch). WAL frames are
// checksummed in a chain, so recovery keeps a prefix of the commits: content committed before the
// pointer's transaction is durable before or with it, and a power loss loses at most the writes
// after the last pointer move (orphan blocks, and that one pointer move whole). A process kill
// loses nothing committed. busy_timeout 60 s (a writer waits for another's commit). A set's batch
// is buffered in memory (reads see it) and written as one IMMEDIATE transaction at Commit.
//
// The driver is github.com/mattn/go-sqlite3 (cgo: the SQLite amalgamation compiled into the binary).
// Its sets satisfy store.Set (and kernel.Store) structurally; package store wraps the Engine.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// chainSet is store.ChainSet (this package does not import store; a test checks they agree).
const chainSet = "host/chain"

// ErrReadOnly is store.ErrReadOnly's text (a write to a read-only set).
var ErrReadOnly = errors.New("store: the set is read only")

const schema = `CREATE TABLE IF NOT EXISTS blocks (cid BLOB PRIMARY KEY, bytes BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS members ("set" TEXT NOT NULL, cid BLOB NOT NULL, PRIMARY KEY ("set", cid)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS pointers ("set" TEXT NOT NULL, name TEXT NOT NULL, cid BLOB NOT NULL, PRIMARY KEY ("set", name)) WITHOUT ROWID;`

// Engine: one SQLite database, every set a slice of it.
type Engine struct {
	db *sql.DB
	q  stmts
}

type stmts struct {
	get, getChain, has, hasChain, stored, ptr, putBlock, putMember, setPtr, entries, pointers *sql.Stmt
}

// Version is the SQLite library's version compiled in.
func Version() string { v, _, _ := sqlite3.Version(); return v }

// Open opens (and makes) the database at path: the three tables, WAL.
func Open(path string) (*Engine, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("_journal_mode", "WAL")
	q.Set("_synchronous", "NORMAL")
	q.Set("_busy_timeout", "60000")
	q.Set("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	if !filepath.IsAbs(path) {
		u = url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: q.Encode()}
	}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlite %s: %w", path, err)
	}
	e := &Engine{db: db}
	prep := func(s string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var st *sql.Stmt
		st, err = db.Prepare(s)
		return st
	}
	const join = `FROM members m JOIN blocks b ON b.cid = m.cid WHERE m.cid = ?1 AND `
	e.q = stmts{
		get:       prep(`SELECT b.bytes ` + join + `(m."set" = ?2 OR m."set" = ?3) LIMIT 1`),
		getChain:  prep(`SELECT b.bytes ` + join + `m."set" = ?2 LIMIT 1`),
		has:       prep(`SELECT 1 FROM members m WHERE m.cid = ?1 AND (m."set" = ?2 OR m."set" = ?3) LIMIT 1`),
		hasChain:  prep(`SELECT 1 FROM members m WHERE m.cid = ?1 AND m."set" = ?2 LIMIT 1`),
		stored:    prep(`SELECT bytes FROM blocks WHERE cid = ?`),
		ptr:       prep(`SELECT cid FROM pointers WHERE "set" = ? AND name = ?`),
		putBlock:  prep(`INSERT OR IGNORE INTO blocks (cid, bytes) VALUES (?, ?)`),
		putMember: prep(`INSERT OR IGNORE INTO members ("set", cid) VALUES (?, ?)`),
		setPtr:    prep(`INSERT INTO pointers ("set", name, cid) VALUES (?, ?, ?) ON CONFLICT ("set", name) DO UPDATE SET cid = excluded.cid`),
		entries:   prep(`SELECT m.cid, b.bytes FROM members m JOIN blocks b ON b.cid = m.cid WHERE m."set" = ? ORDER BY m.cid`),
		pointers:  prep(`SELECT name, cid FROM pointers WHERE "set" = ?`),
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("sqlite %s: %w", path, err)
	}
	return e, nil
}

// Set: one set; reads fall back to the chain set unless name is it.
func (e *Engine) Set(name string, readOnly bool) (*Set, error) {
	return &Set{e: e, name: name, ro: readOnly}, nil
}

// Sets: every set that holds a block or a pointer, in name order.
func (e *Engine) Sets() ([]string, error) {
	rows, err := e.db.Query(`SELECT "set" FROM members UNION SELECT "set" FROM pointers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out, rows.Err()
}

func (e *Engine) Close() error { return e.db.Close() }

type batch struct {
	blocks   map[string][]byte
	pointers map[string][]byte
}

func clone(b []byte) []byte { return append([]byte(nil), b...) }

// Set is one set of the database (store.Set, kernel.Store). One goroutine at a time.
type Set struct {
	e    *Engine
	name string
	ro   bool
	tx   *batch
}

func (s *Set) one(st, chain *sql.Stmt, cid []byte, dst any) (bool, error) {
	var row *sql.Row
	if s.name == chainSet {
		row = chain.QueryRow(cid, s.name)
	} else {
		row = st.QueryRow(cid, s.name, chainSet)
	}
	if err := row.Scan(dst); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Set) Get(cid []byte) ([]byte, bool, error) {
	if s.tx != nil {
		if v, ok := s.tx.blocks[string(cid)]; ok {
			return clone(v), true, nil
		}
	}
	var b []byte
	ok, err := s.one(s.e.q.get, s.e.q.getChain, cid, &b)
	if !ok || err != nil {
		return nil, false, err
	}
	if b == nil {
		b = []byte{}
	}
	return b, true, nil
}

func (s *Set) Has(cid []byte) (bool, error) {
	if s.tx != nil {
		if _, ok := s.tx.blocks[string(cid)]; ok {
			return true, nil
		}
	}
	var one int
	return s.one(s.e.q.has, s.e.q.hasChain, cid, &one)
}

func (s *Set) Put(cid, data []byte) error {
	if s.ro {
		return ErrReadOnly
	}
	if s.tx != nil {
		if _, ok := s.tx.blocks[string(cid)]; !ok {
			var stored []byte
			switch err := s.e.q.stored.QueryRow(cid).Scan(&stored); {
			case err == nil:
				data = stored // a block's bytes never change
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
			s.tx.blocks[string(cid)] = clone(data)
		}
		return nil
	}
	return s.write(&batch{blocks: map[string][]byte{string(cid): data}})
}

func (s *Set) Pointer(name string) ([]byte, bool, error) {
	if s.tx != nil {
		if v, ok := s.tx.pointers[name]; ok {
			return clone(v), true, nil
		}
	}
	var c []byte
	if err := s.e.q.ptr.QueryRow(s.name, name).Scan(&c); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return c, true, nil
}

func (s *Set) SetPointer(name string, cid []byte) error {
	if s.ro {
		return ErrReadOnly
	}
	if s.tx != nil {
		s.tx.pointers[name] = clone(cid)
		return nil
	}
	return s.write(&batch{pointers: map[string][]byte{name: cid}})
}

func (s *Set) Begin() error {
	s.tx = &batch{blocks: map[string][]byte{}, pointers: map[string][]byte{}}
	return nil
}

func (s *Set) Commit() error {
	t := s.tx
	s.tx = nil
	if t == nil || (len(t.blocks) == 0 && len(t.pointers) == 0) {
		return nil
	}
	return s.write(t)
}

func (s *Set) Rollback() error { s.tx = nil; return nil }

func (s *Set) ReadOnly() bool { return s.ro }

// write: one transaction (BEGIN IMMEDIATE) for the whole batch; synchronous=FULL when it moves a
// pointer (the WAL fsynced at its commit), NORMAL otherwise.
func (s *Set) write(t *batch) (err error) {
	ctx := context.Background()
	conn, err := s.e.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if len(t.pointers) > 0 {
		if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = FULL"); err != nil {
			return err
		}
		defer func() {
			if _, e := conn.ExecContext(ctx, "PRAGMA synchronous = NORMAL"); e != nil && err == nil {
				err = e
			}
		}()
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	pb, pm, sp := tx.Stmt(s.e.q.putBlock), tx.Stmt(s.e.q.putMember), tx.Stmt(s.e.q.setPtr)
	for k, v := range t.blocks {
		if _, err := pb.Exec([]byte(k), v); err != nil {
			tx.Rollback()
			return err
		}
		if _, err := pm.Exec(s.name, []byte(k)); err != nil {
			tx.Rollback()
			return err
		}
	}
	for n, c := range t.pointers {
		if _, err := sp.Exec(s.name, n, c); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// Entries: every block the set holds (not the chain set's), in CID byte order.
func (s *Set) Entries(fn func(cid, data []byte) error) error {
	rows, err := s.e.q.entries.Query(s.name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c, b []byte
		if err := rows.Scan(&c, &b); err != nil {
			return err
		}
		if b == nil {
			b = []byte{}
		}
		if err := fn(c, b); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Pointers: the set's committed pointers.
func (s *Set) Pointers() (map[string][]byte, error) {
	rows, err := s.e.q.pointers.Query(s.name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var n string
		var c []byte
		if err := rows.Scan(&n, &c); err != nil {
			return nil, err
		}
		out[n] = c
	}
	return out, rows.Err()
}
