package front

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ipfs/go-cid"
	ipldcbor "github.com/ipld/go-ipld-prime/codec/dagcbor"
	"github.com/ipld/go-ipld-prime/codec/dagjson"
	"github.com/ipld/go-ipld-prime/datamodel"
	"github.com/ipld/go-ipld-prime/fluent/qp"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/ipld/go-ipld-prime/node/basicnode"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/store"
)

// FactsPath: the read of an instance's facts at its origin, on a host that turns it on
// (Options.Facts): the host's own read, no kernel, nothing recorded, anyone.
//
//	name=<name> | prefix=<a name prefix>, after=<tick>.<i>, limit=<n>, latest=true|false
//	    → [{name, version: {tick, i}, record, id}], newest last
//	id=<content ID>
//	    → [{id, record}], or [] when this instance holds no such block
//
// in DAG-JSON (bytes {"/": {"bytes": "<base64>"}}, a link {"/": "<ID>"}). The names, the rows, their
// order and the refusal of a bad query are those of the kernel's `facts` (kernel-zig/src/program.zig
// eventsQueryOf, contentOf); the record is as stored: a step's links are not followed, a typed fact
// is its type's stored form.
const FactsPath = CardPath + "/facts"

// factsWant: the kernel's words for a query it refuses (program.zig EVENTS_WANT).
const factsWant = "facts: want {name: <a name> | prefix: <a name prefix>, after?: {tick, i}, limit?: <n > 0>, latest?: bool}"

var errFactsQuery = &hostError{http.StatusBadRequest, "ERR_BAD_REQUEST", factsWant}

// The codecs whose content is its bytes (kernel-zig: BITCOIN_BLOCK, BITCOIN_TX).
const (
	codecBitcoinBlock = 0xb0
	codecBitcoinTx    = 0xb1
)

// isFacts: whether a request is the facts read's — a GET whose route is FactsPath exactly.
func isFacts(method, path string, base int) bool {
	return method == http.MethodGet && routeOf(path, base) == FactsPath
}

// facts: the facts read of h (known() already passed). The answer is made inside one view (its
// keys one snapshot) and written after it.
func (f *Front) facts(ctx context.Context, w http.ResponseWriter, h, rawQuery string) {
	q, id, err := factsQueryOf(rawQuery)
	if err != nil {
		writeHostError(w, errFactsQuery)
		return
	}
	var out bytes.Buffer
	if err := f.o.Pool.View(ctx, h, func(v store.View) error {
		if id.Defined() {
			return blockRows(&out, v, id)
		}
		return factRows(&out, v, q)
	}); err != nil {
		f.failed(w, h, "the facts read", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(out.Bytes())
}

var errBadFactsQuery = errors.New("not a facts query")

// factsQueryOf: the query as the kernel's eventsQueryOf reads it, from text; or id, the one block
// asked for. A parameter it does not know is passed over, as the kernel passes over a key.
func factsQueryOf(raw string) (q store.FactsQuery, id cid.Cid, err error) {
	bad := func() (store.FactsQuery, cid.Cid, error) { return store.FactsQuery{}, cid.Undef, errBadFactsQuery }
	vs, err := url.ParseQuery(raw)
	if err != nil {
		return bad()
	}
	one := 0
	for _, k := range []string{"name", "prefix", "id", "source", "after", "limit", "latest"} {
		if len(vs[k]) > 1 || !utf8.ValidString(vs.Get(k)) {
			return bad() // a map holds a key once, and text is UTF-8
		}
		if vs.Has(k) && (k == "name" || k == "prefix" || k == "id") {
			one++
		}
	}
	if one != 1 || vs.Has("source") {
		return bad()
	}
	if vs.Has("id") {
		if id, err = cid.Decode(vs.Get("id")); err != nil {
			return bad()
		}
		return store.FactsQuery{}, id, nil
	}
	q.Name, q.Prefix = vs.Get("name"), vs.Has("prefix")
	if q.Prefix {
		q.Name = vs.Get("prefix")
	}
	if vs.Has("after") {
		tick, i, _ := strings.Cut(vs.Get("after"), ".")
		var tok, iok bool
		q.AfterTick, tok = intOf(tick)
		q.AfterI, iok = intOf(i)
		if !tok || !iok {
			return bad()
		}
		q.HasAfter = true
	}
	if vs.Has("limit") {
		n, ok := intOf(vs.Get("limit"))
		if !ok || n <= 0 {
			return bad()
		}
		q.Limit = int(min(n, math.MaxInt))
	}
	switch {
	case !vs.Has("latest") || vs.Get("latest") == "false":
	case vs.Get("latest") == "true":
		q.Latest = true
	default:
		return bad()
	}
	return q, cid.Undef, nil
}

// intOf: a decimal integer, one past int64 taken as the nearest int64 (as the kernel clamps it).
func intOf(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil || errors.Is(err, strconv.ErrRange)
}

// factRows: q's rows, each with its content (contentOf). Each is encoded alone, so a record DAG-JSON
// cannot carry (an integer past int64: the codec's) is named in the error.
func factRows(out *bytes.Buffer, s store.Store, q store.FactsQuery) error {
	rows, err := store.Facts(s, q)
	if err != nil {
		return err
	}
	out.WriteByte('[')
	for i, r := range rows {
		if i > 0 {
			out.WriteByte(',')
		}
		rec, err := contentOf(s, r.Record)
		if err == nil {
			err = writeRow(out, 4, func(ma datamodel.MapAssembler) {
				qp.MapEntry(ma, "name", qp.String(r.Name))
				qp.MapEntry(ma, "version", qp.Map(2, func(ma datamodel.MapAssembler) {
					qp.MapEntry(ma, "tick", qp.Int(r.Tick))
					qp.MapEntry(ma, "i", qp.Int(r.I))
				}))
				qp.MapEntry(ma, "record", qp.Node(rec))
				qp.MapEntry(ma, "id", qp.Link(cidlink.Link{Cid: r.Record}))
			})
		}
		if err != nil {
			return fmt.Errorf("the fact %s at %d.%d: %w", r.Name, r.Tick, r.I, err)
		}
	}
	out.WriteByte(']')
	return nil
}

// writeRow: one row of an answer, in DAG-JSON.
func writeRow(out *bytes.Buffer, size int64, fields func(datamodel.MapAssembler)) error {
	n, err := qp.BuildMap(basicnode.Prototype.Any, size, fields)
	if err != nil {
		return err
	}
	return dagjson.Encode(n, out)
}

// contentOf: a fact's content by its ID's format, as the kernel's contentOf: a zero hash null; a
// bitcoin transaction's or header's bytes, null when this instance does not hold it; a dag-cbor
// record decoded; any other format (a file tree) null. A block of those last two not held: an error.
func contentOf(s store.Store, c cid.Cid) (datamodel.Node, error) {
	if zeroID(c) {
		return datamodel.Null, nil
	}
	b, held, err := s.Get(c.Bytes())
	if err != nil {
		return nil, err
	}
	switch codec := c.Prefix().Codec; {
	case codec == codecBitcoinBlock || codec == codecBitcoinTx:
		if !held {
			return datamodel.Null, nil
		}
		return basicnode.NewBytes(b), nil
	case !held:
		return nil, fmt.Errorf("the block %s is not held", c)
	case codec == cid.DagCBOR:
		return recordOf(b, c)
	}
	return datamodel.Null, nil
}

// blockRows: the block c, when this instance holds it: a dag-cbor one decoded, any other its bytes.
func blockRows(out *bytes.Buffer, s store.Store, c cid.Cid) error {
	b, held, err := s.Get(c.Bytes())
	if err != nil {
		return err
	}
	out.WriteByte('[')
	if held {
		rec := basicnode.NewBytes(b)
		if c.Prefix().Codec == cid.DagCBOR {
			if rec, err = recordOf(b, c); err != nil {
				return err
			}
		}
		if err := writeRow(out, 2, func(ma datamodel.MapAssembler) {
			qp.MapEntry(ma, "id", qp.Link(cidlink.Link{Cid: c}))
			qp.MapEntry(ma, "record", qp.Node(rec))
		}); err != nil {
			return fmt.Errorf("the block %s: %w", c, err)
		}
	}
	out.WriteByte(']')
	return nil
}

// recordOf: a dag-cbor block decoded; the codec's own default bounds on size and depth are lifted
// (the block is this store's).
func recordOf(b []byte, c cid.Cid) (datamodel.Node, error) {
	nb := basicnode.Prototype.Any.NewBuilder()
	opts := ipldcbor.DecodeOptions{AllowLinks: true, AllocationBudget: math.MaxInt64, MaxDepth: math.MaxInt64}
	if err := opts.Decode(nb, bytes.NewReader(b)); err != nil {
		return nil, fmt.Errorf("the record %s: %w", c, err)
	}
	return nb.Build(), nil
}

// zeroID: an ID whose digest is all zero, "nothing is there" (program.zig isZeroId).
func zeroID(c cid.Cid) bool {
	d, err := mh.Decode(c.Hash())
	return err == nil && len(d.Digest) > 0 && len(bytes.Trim(d.Digest, "\x00")) == 0
}
