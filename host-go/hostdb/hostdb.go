// Package hostdb is the host's management database, $SKEIN_HOME/host.db: the port of the Node
// host's HostDb (src/host/instances.ts:22-415) — the same tables (ddl.go), the same SQL, one method
// per HostDb method with the same semantics. A Node home's host.db opens as it is, and the TS HostDb
// opens one this package wrote. Times the Node host stamps with `new Date()` (created_at,
// updated_at, status_seen.at) are stamped here with the wall clock, in toISOString's form.
package hostdb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/shruggr/skein/host-go/door"
)

// Handle: one hostname label (lower-case letters, digits and "-", at most 63, no "-" at either end)
// (instances.ts:107).
var Handle = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// TokenHandle: a path-only handle, a token id <txid>_<vout> (instances.ts:115).
var TokenHandle = regexp.MustCompile(`^[0-9a-f]{64}_[0-9]+$`)

// ValidHandle: a handle this host takes — a hostname label, or a path-only token id (:118).
func ValidHandle(h string) bool { return Handle.MatchString(h) || TokenHandle.MatchString(h) }

// PathOnly: a token id, reached by /@<handle> and never by a hostname (:121).
func PathOnly(h string) bool { return TokenHandle.MatchString(h) }

// Row is one instance row (InstanceRow, :128-159). nil: NULL.
type Row struct {
	Handle, Domain            string
	Identity                  *string
	Store                     string
	Tree, Source, Knows       *string
	Status                    string
	CreatedAt                 string
	Topics, Libp2p, Announced *string
}

// Fields are what Add sets (RowFields, :165); nil: absent (the row keeps its value, or the
// column's default on insert).
type Fields struct {
	Domain, Identity, Store, Tree, Source, Knows, Status, Topics, Libp2p *string
}

// TopicsOf: the overlay names a row is routed by — its topics column, a list (none: empty) (:170).
func TopicsOf(r Row) []string {
	if r.Topics == nil || *r.Topics == "" {
		return []string{}
	}
	var l []string
	_ = json.Unmarshal([]byte(*r.Topics), &l)
	if l == nil {
		l = []string{}
	}
	return l
}

// DB is an open host.db.
type DB struct{ db *sql.DB }

// Open opens host.db at path as Node's HostDb does (:191-205): node:sqlite's DatabaseSync defaults
// (one connection, foreign keys on), busy_timeout 5000; read-write: the tables made and older files'
// columns added; readOnly: an existing file, no schema, no migration.
func Open(path string, readOnly bool) (*DB, error) {
	q := url.Values{}
	q.Set("_busy_timeout", "5000")
	q.Set("_foreign_keys", "1")
	if readOnly {
		q.Set("mode", "ro")
	} else {
		q.Set("mode", "rwc")
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	if !filepath.IsAbs(path) {
		u = url.URL{Scheme: "file", Opaque: url.PathEscape(path), RawQuery: q.Encode()}
	}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(0)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	d := &DB{db: db}
	if readOnly {
		return d, nil
	}
	if _, err := db.Exec(ddl); err != nil {
		db.Close()
		return nil, err
	}
	cols := map[string]bool{}
	rows, err := db.Query("PRAGMA table_info(instances)")
	if err != nil {
		db.Close()
		return nil, err
	}
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			db.Close()
			return nil, err
		}
		cols[name] = true
	}
	rows.Close()
	for _, c := range []string{"source", "knows", "topics", "libp2p", "announced"} {
		if !cols[c] {
			if _, err := db.Exec("ALTER TABLE instances ADD COLUMN " + c + " TEXT"); err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	return d, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

// isoNow: new Date().toISOString().
func isoNow() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// changed: a statement's changes > 0.
func changed(r sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

func count(r sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// ------------------------------------------------------------ instances

var fieldNames = []string{"domain", "identity", "store", "tree", "source", "knows", "status", "topics", "libp2p"}

func (f Fields) list() []*string {
	return []*string{f.Domain, f.Identity, f.Store, f.Tree, f.Source, f.Knows, f.Status, f.Topics, f.Libp2p}
}

// Add inserts handle, or updates the given fields of the row that has it (:211-224). A new row needs
// a store and a valid handle.
func (d *DB) Add(handle string, f Fields) (Row, error) {
	if f.Libp2p != nil && *f.Libp2p != "on" && *f.Libp2p != "off" {
		return Row{}, fmt.Errorf("libp2p: on | off (or none: the default rule), not %s", door.Stringify(*f.Libp2p))
	}
	var set []string
	var vals []any
	for i, v := range f.list() {
		if v != nil {
			set = append(set, fieldNames[i])
			vals = append(vals, *v)
		}
	}
	_, had, err := d.Get(handle)
	if err != nil {
		return Row{}, err
	}
	if had {
		if len(set) > 0 {
			q := "UPDATE instances SET "
			for i, k := range set {
				if i > 0 {
					q += ", "
				}
				q += k + " = ?"
			}
			if _, err := d.db.Exec(q+" WHERE handle = ?", append(vals, handle)...); err != nil {
				return Row{}, err
			}
		}
	} else {
		if !ValidHandle(handle) {
			return Row{}, fmt.Errorf(`bad handle %s: lower-case letters, digits and "-", at most 63, as a hostname label; or a token id <txid>_<vout> (path-only, #161)`, door.Stringify(handle))
		}
		if f.Store == nil || *f.Store == "" {
			return Row{}, fmt.Errorf("%s: a new instance needs a store", handle)
		}
		cols := append(append([]string{"handle"}, set...), "created_at")
		q, marks := "INSERT INTO instances (", ""
		for i, c := range cols {
			if i > 0 {
				q += ", "
				marks += ", "
			}
			q += c
			marks += "?"
		}
		args := append(append([]any{handle}, vals...), isoNow())
		if _, err := d.db.Exec(q+") VALUES ("+marks+")", args...); err != nil {
			return Row{}, err
		}
	}
	r, _, err := d.Get(handle)
	return r, err
}

// scanRows reads SELECT * rows of instances by column name (an older file's extra columns unread).
func scanRows(rows *sql.Rows) ([]Row, error) {
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []Row
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		var r Row
		for i, c := range cols {
			v := vals[i]
			opt := func() *string {
				if !v.Valid {
					return nil
				}
				s := v.String
				return &s
			}
			switch c {
			case "handle":
				r.Handle = v.String
			case "domain":
				r.Domain = v.String
			case "identity":
				r.Identity = opt()
			case "store":
				r.Store = v.String
			case "tree":
				r.Tree = opt()
			case "source":
				r.Source = opt()
			case "knows":
				r.Knows = opt()
			case "status":
				r.Status = v.String
			case "created_at":
				r.CreatedAt = v.String
			case "topics":
				r.Topics = opt()
			case "libp2p":
				r.Libp2p = opt()
			case "announced":
				r.Announced = opt()
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) one(q string, args ...any) (Row, bool, error) {
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return Row{}, false, err
	}
	l, err := scanRows(rows)
	if err != nil || len(l) == 0 {
		return Row{}, false, err
	}
	return l[0], true, nil
}

// Get: the row of handle.
func (d *DB) Get(handle string) (Row, bool, error) {
	return d.one("SELECT * FROM instances WHERE handle = ?", handle)
}

// IdentityOf: the identity handle@domain names (BRC-169's answer); false: no row, or no identity.
func (d *DB) IdentityOf(handle, domain string) (string, bool, error) {
	var id sql.NullString
	err := d.db.QueryRow("SELECT identity FROM instances WHERE handle = ? AND domain = ?", handle, domain).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil || !id.Valid {
		return "", false, err
	}
	return id.String, true, nil
}

// List: every row, or those with status ("": all), by created_at then handle.
func (d *DB) List(status string) ([]Row, error) {
	var rows *sql.Rows
	var err error
	if status != "" {
		rows, err = d.db.Query("SELECT * FROM instances WHERE status = ? ORDER BY created_at, handle", status)
	} else {
		rows, err = d.db.Query("SELECT * FROM instances ORDER BY created_at, handle")
	}
	if err != nil {
		return nil, err
	}
	l, err := scanRows(rows)
	if l == nil {
		l = []Row{}
	}
	return l, err
}

// knowsColumn: the knows column for a list of handles ("*" among them: everyone); empty: NULL (:181-185).
func knowsColumn(handles []string) any {
	seen := map[string]bool{}
	var k []string
	for _, h := range handles {
		if h == "*" {
			return string(door.Stringify([]string{"*"}))
		}
		if !seen[h] {
			seen[h] = true
			k = append(k, h)
		}
	}
	if len(k) == 0 {
		return nil
	}
	return string(door.Stringify(k))
}

// SetKnows: which handles a row knows (["*"]: every other row); false: no such row.
func (d *DB) SetKnows(handle string, handles []string) (bool, error) {
	return changed(d.db.Exec("UPDATE instances SET knows = ? WHERE handle = ?", knowsColumn(handles), handle))
}

// SetTopics: the overlay names a row is routed by (an empty list is NULL); false: no such row.
func (d *DB) SetTopics(handle string, topics []string) (bool, error) {
	var v any
	if len(topics) > 0 {
		v = string(door.Stringify(topics))
	}
	return changed(d.db.Exec("UPDATE instances SET topics = ? WHERE handle = ?", v, handle))
}

// SetAnnounced: the place <s>.<i>.<thread> of the last admission whose gossip the host is done with.
func (d *DB) SetAnnounced(handle, place string) (bool, error) {
	return changed(d.db.Exec("UPDATE instances SET announced = ? WHERE handle = ?", place, handle))
}

// ClearLibp2p: a row's libp2p setting back to the default rule (NULL) — Node's add with `libp2p: null`, which
// Fields cannot say (nil there is "not given"); false: no such row.
func (d *DB) ClearLibp2p(handle string) (bool, error) {
	return changed(d.db.Exec("UPDATE instances SET libp2p = NULL WHERE handle = ?", handle))
}

// SetStatus: a row's status; false: no such row.
func (d *DB) SetStatus(handle, status string) (bool, error) {
	return changed(d.db.Exec("UPDATE instances SET status = ? WHERE handle = ?", status, handle))
}

// Remove: the row (not its store or wallet); false: there was none.
func (d *DB) Remove(handle string) (bool, error) {
	return changed(d.db.Exec("DELETE FROM instances WHERE handle = ?", handle))
}

// ByIdentity: the enabled row whose identity is identity.
func (d *DB) ByIdentity(identity string) (Row, bool, error) {
	return d.one("SELECT * FROM instances WHERE identity = ? AND status = 'enabled'", identity)
}

// ------------------------------------------------------------ settings

// Setting: a host setting, if set.
func (d *DB) Setting(key string) (string, bool, error) {
	var v string
	err := d.db.QueryRow("SELECT value FROM host_settings WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// SetSetting: a host setting set.
func (d *DB) SetSetting(key, value string) error {
	_, err := d.db.Exec("INSERT INTO host_settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

// HostSkein: the host skein's row (the setting host_skein), if any.
func (d *DB) HostSkein() (Row, bool, error) {
	h, ok, err := d.Setting("host_skein")
	if err != nil || !ok || h == "" {
		return Row{}, false, err
	}
	return d.Get(h)
}
