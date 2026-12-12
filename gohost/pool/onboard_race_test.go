package pool

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The onboard app (SKEIN_ONBOARD_DIR) and the signer app (SKEIN_SIGNER_DIR) on two writers that share
// no queue: a check's pass holds only at its admitting step, so onboard's `register` handler reads
// the key's and the handle's facts again before it binds, and those reads are its write's conditions.

const obRaceHandle = "accounts"

var obRaceConfig = map[string]any{"domain": "localhost", "origin": "http://accounts.localhost",
	"messagebox": "http://accounts.localhost/messagebox", "name": "test host"}

// folderFiles: every regular file under dir as the image's {path, mode, blob} (as the stock host's
// boot walks a folder), each blob put in given.
func folderFiles(t testing.TB, given map[string][]byte, dir string) []any {
	t.Helper()
	var out []any
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		r, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		mode := "100644"
		if info.Mode()&0o100 != 0 {
			mode = "100755"
		}
		c, obj := imagetest.Blob(b)
		given[string(c.Bytes())] = obj
		out = append(out, map[string]any{"path": filepath.ToSlash(r), "mode": mode, "blob": c})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// onboardImage: the instance h made from skein's default rows, onboard's own image rows, onboard
// (configured) and the signer app, identity ik — through Pool.Image (its first step written).
func onboardImage(t testing.TB, p *Pool, h string, ik *ec.PrivateKey) {
	t.Helper()
	onboard, rows := apptest.Onboard(t, obRaceConfig)
	signerApp := apptest.Signer(t)
	given := map[string][]byte{}
	var defaults []any
	if err := json.Unmarshal(readFile(t, "images/default/etc/routes.json"), &defaults); err != nil {
		t.Fatal(err)
	}
	jsonFile := func(path string, v any) map[string]any {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		c, obj := imagetest.Blob(b)
		given[string(c.Bytes())] = obj
		return map[string]any{"path": path, "mode": "100644", "blob": c}
	}
	image := []any{
		jsonFile("etc/routes.json", defaults),
		jsonFile("etc/config.json", map[string]any{}),
		jsonFile("etc/apps.json", map[string]any{"install": []string{"/apps/onboard", "/apps/signer"}, "routes": rows}),
	}
	image, kern := imagetest.WithKernel(given, image)
	apps := map[string]any{"/apps/onboard": folderFiles(t, given, onboard), "/apps/signer": folderFiles(t, given, signerApp)}
	in := map[string]any{"image": image, "apps": apps, "identity": ik.PubKey().Compressed(), "handle": h}
	b, err := dagcbor.Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	c, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		t.Fatal(err)
	}
	given[string(c.Bytes())] = b
	out, err := p.Image(context.Background(), h, kern, given, c, time.Unix(1, 0))
	if err != nil || !out.Wrote {
		t.Fatalf("the image of %s: %+v %s %v", h, out, bodyOf(out.Response), err)
	}
}

// registration: the JSON body of `from` registering name at the domain (onboard's
// {username, identityKey, signature}: [2, "skein register"], key ID the name, counterparty anyone,
// over "register <name>@<domain>").
func registration(t testing.TB, from *ec.PrivateKey, name string) []byte {
	t.Helper()
	w, err := wallet.NewCompletedProtoWallet(from)
	if err != nil {
		t.Fatal(err)
	}
	s, err := w.CreateSignature(context.Background(), wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "skein register"},
		KeyID:        name,
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone},
	}, Data: []byte("register " + name + "@" + obRaceConfig["domain"].(string))}, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"username": name, "identityKey": from.PubKey().ToDERHex(), "signature": hex.EncodeToString(s.Signature.Serialize())})
	return b
}

// D-5 TWO REGISTRATIONS OF ONE NAME, TWO KEYS, TWO WRITERS. A and B each register dave over BRC-104;
// both pass onboard.registrable at their admitting steps (nothing bound yet). Then their handlers' due
// calls on TWO WRITERS below the queue: A's `start` runs on wa — it reads onboard/key/<A> and
// onboard/handle/dave (absent), states both and launches its key work — and, before its write lands,
// B's `start` runs on wb and lands the same way. A's write is then refused (its read of
// onboard/handle/dave changed), and A's call runs again: it reads dave bound to B and answers 409
// ERR_HANDLE_TAKEN, binding nothing. B's thread then finishes: exactly one certificate of dave, B's.
func TestOnboardRegisterTwoWriters(t *testing.T) {
	apptest.Onboard(t, obRaceConfig) // the variables named, or skip
	apptest.Signer(t)
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			ik, ka, kb := newKey(t), newKey(t), newKey(t)
			wl, _ := counted(t, e, ik)
			sg := &brcSigner{id: ik.PubKey().Compressed()}
			p, _ := newPool(t, e, ws, Config{Wallet: wl, BRC104: sg.sign})
			h := obRaceHandle
			onboardImage(t, p, h, ik)
			ya, yb := shake(t, p, h, ka), shake(t, p, h, kb)
			x, _ := brc104Typed(t, ka, ik, ya, "/account/register", "application/json", registration(t, ka, "dave"))
			y, _ := brc104Typed(t, kb, ik, yb, "/account/register", "application/json", registration(t, kb, "dave"))
			var tx, ty cid.Cid
			below(t, p, h, func(w *Writer) {
				tx, ty = commitAlone(t, w, x), commitAlone(t, w, y)
			})
			from := ws.count()
			below(t, p, h, func(wa *Writer) {
				below(t, p, h, func(wb *Writer) {
					fired := false
					ws.setBefore(func(set string) {
						if set != h || fired {
							return
						}
						fired = true
						if d := dueW(t, wb, ty); !d.Stepped {
							t.Errorf("B's start: %+v", d)
						}
					})
					if d := dueW(t, wa, tx); !d.Stepped {
						t.Fatalf("A's start: %+v", d)
					}
					ws.setBefore(nil)
				})
			})
			cs := ws.since(from)
			if len(cs) != 3 || cs[0].err != nil || cs[2].err != nil {
				t.Fatalf("%d commits: %+v", len(cs), cs)
			}
			refusedOn(t, cs[1].err, "onboard/handle/dave")
			a, _ := answerOf(t, p, h, tx)["answer"].(map[string]any)
			body, _ := a["body"].([]byte)
			if st, _ := a["status"].(int64); st != 409 || !strings.Contains(string(body), `"code":"ERR_HANDLE_TAKEN"`) {
				t.Fatalf("A's answer: %v %s", a, body)
			}
			if err := runDue(p, h); err != nil {
				t.Fatal(err)
			}
			if !endedOn(t, p, h, ty) {
				t.Fatal("B's registration did not end")
			}
			onView(t, p, h, func(v store.View) {
				if n := len(versionsOf(t, v, "onboard/certificate/dave")); n != 1 {
					t.Fatalf("%d certificates of dave, want 1", n)
				}
				binds := versionsOf(t, v, "onboard/handle/dave")
				if len(binds) != 1 || !strings.Contains(string(readMap(t, v, binds[0].Record)["subject"].([]byte)), string(kb.PubKey().Compressed())) {
					t.Fatalf("dave's bindings: %v", binds)
				}
				if n := len(versionsOf(t, v, "onboard/key/"+hex.EncodeToString(ka.PubKey().Compressed()))); n != 0 {
					t.Fatalf("A's key fact: %d, want none", n)
				}
			})
		})
	})
}
