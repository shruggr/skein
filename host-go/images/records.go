package images

// The records an install sends (src/runtime/programs.ts programRecord, rawCid, wasmKind;
// src/client/bundle.ts chunk/encodeBundle): program records, module CIDs, ≤ 1 MiB objects bundles.

import (
	"github.com/shruggr/skein/host-go/cbor"
)

// Rec is a block: its CID (binary) and its bytes.
type Rec struct {
	CID   []byte
	Bytes []byte
}

// encodeRec is cid.ts encode: a value as a dag-cbor block.
func encodeRec(v any) (Rec, error) {
	b, err := cbor.Encode(v)
	if err != nil {
		return Rec{}, err
	}
	return Rec{CID: cbor.OfDagCbor(b), Bytes: b}, nil
}

// wasmKind is programs.ts wasmKind: "module", "component" or "".
func wasmKind(b []byte) string {
	if len(b) < 8 || b[0] != 0 || b[1] != 0x61 || b[2] != 0x73 || b[3] != 0x6d {
		return ""
	}
	if b[4] == 1 && b[5] == 0 && b[6] == 0 && b[7] == 0 {
		return "module"
	}
	if b[4] == 0x0d && b[5] == 0 && b[6] == 1 && b[7] == 0 {
		return "component"
	}
	return ""
}

// programRecord is programs.ts programRecord over bin/<name>.json's {inputs, services, description}
// (meta: the parsed file, or nil), with `app` (plan.ts:200).
func programRecord(name string, module []byte, meta any, app string) map[string]any {
	inputs := map[string]any{"message": "cid", "body": "cid", "box": "string", "sender": "identity"}
	var in, sv, desc any = inputs, []any{}, name + " (from the system tree)"
	if v, ok := field(meta, "inputs"); ok && v != nil {
		in = plain(v)
	}
	if v, ok := field(meta, "services"); ok && v != nil {
		sv = plain(v)
	}
	if v, ok := field(meta, "description"); ok && v != nil {
		desc = plain(v)
	}
	return map[string]any{
		"kind": "program", "name": name, "code": map[string]any{"wasm": cbor.CID(module)},
		"inputs": in, "services": sv, "description": desc, "app": app,
	}
}

// BundleLimit is bundle.ts BUNDLE_LIMIT.
const BundleLimit = 1 << 20

// chunk is bundle.ts chunk (no root): records into bundles of at most `limit` by its estimate; a
// record alone over the limit travels alone.
func chunk(records []Rec, limit int) ([][]byte, error) {
	const perRecord, header = 64, 16
	var out [][]byte
	var batch []Rec
	size := header
	flush := func() error {
		b, err := encodeBundle(batch)
		if err != nil {
			return err
		}
		out = append(out, b)
		return nil
	}
	for _, r := range records {
		n := len(r.Bytes) + perRecord
		if len(batch) > 0 && size+n > limit {
			if err := flush(); err != nil {
				return nil, err
			}
			batch, size = nil, header
		}
		batch = append(batch, r)
		size += n
	}
	if len(batch) > 0 {
		if err := flush(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func encodeBundle(records []Rec) ([]byte, error) {
	list := make([]any, len(records))
	for i, r := range records {
		list[i] = map[string]any{"cid": cbor.CID(r.CID), "bytes": r.Bytes}
	}
	return cbor.Encode(map[string]any{"records": list})
}
