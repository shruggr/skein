# skein

A skein is an instance: a machine whose whole state is facts, changed only by recorded steps. Apps are
WebAssembly programs installed in it. Every step is a pure function of what arrived and what the
instance held, so anyone with an instance's steps can follow everything it did. A host runs many
instances, keeps their store, holds their keys, and serves them over HTTP.

This repository holds the kernel (`kernel-zig/`), skein's host (`gohost/`, the binary `skein`), the
default image and these docs. Apps live in their own repositories, written against
[skein-sdk](https://github.com/shruggr/skein-sdk).

## Docs

- [docs/MODEL.md](docs/MODEL.md): the model. Instances, facts, steps and threads, the one kernel call,
  checks, what each part guarantees. Read it first.
- [docs/APPS.md](docs/APPS.md): writing an app, with a worked example.
- [docs/HOST.md](docs/HOST.md): running skein's host, and building another.
- [docs/CHAIN.md](docs/CHAIN.md): the chain, from an app's side and the host's.
- [kernel-zig/README.md](kernel-zig/README.md): the kernel's reference: its records, fact names, the
  `skein` imports, the store's index, building the kernel.
- [images/README.md](images/README.md): images.
- [skein-sdk's README](https://github.com/shruggr/skein-sdk/blob/rt-b/README.md): the SDK's modules
  and the 21 imports.

## State of things (2026-12-12)

Everything described in these docs is on the branch `rt-b` of skein, skein-sdk, skein-signer and
skein-onboard. Nothing of it is released. The released line (0.9.x, CHANGES.md) is a different design
and does not read these stores.

Built and tested: the wasm kernel and its one call; steps and the route table as facts; the native Go
host with the host instance and the chain instance; a row names its door (`kernel.brc104`, the default
`kernel.full`, or an app's), the host only routing; the chain
(submit; the chain app with its one function `chain.beef`, a check and a step alike, a passing
submit recording `chain/tx/<txid>` for each transaction of the BEEF, and the host's proofs, headers,
spends and rejections brought to its rows; a BEEF kept taken apart); `on` within an
instance; subscriptions between instances, whose delivery carries the fact and meets the request door;
the signer app and the onboard app.

Not built, or open:

- A signed client (BRC-104, or a default-door signature part) whose request got `504 ERR_TIMEOUT` (a host started with
  `-answer-wait` set) or `503 ERR_STOPPING` has no way today to fetch that thread's answer. An unsigned
  client sends the identical request again.
- No tool builds an app's records for installing it into a running instance; apps are installed from
  an image when an instance is made.
- Allowed today; open: an app may look up the kernel's facts (`kernel/…`) and other apps' facts of its
  instance, and `on` a `kernel/…` name.

Unsettled (built, subject to change):

- `chain` as a source for `facts` and for subscriptions;
- the chain instance and its rejection statement `chain/rejected/<txid>`;
- a host service's answer as an arrival for a waiting thread: `srv` has no answer today;
- attestations between instances;
- that the gohost package `pool` ties the general wiring (the services `due`, `follow`,
  `chain/status`) to skein's host's own queue.

Not ported to this design yet: the accounts host (it does not build against `rt-b` until the
messagebox's live follow moves to the store readers), the messagebox, the overlay, Open Exchange.

Issues are on this repository's GitHub issues.

## Quick start

This builds `skein`, runs it on a scratch home, claims its host instance, makes an instance from an
image with the worked app of [APPS.md](docs/APPS.md), and calls the app. You need Go 1.27.2 and Zig
0.16.0 (`mise install` reads `mise.toml`). Work in one folder holding, side by side, this repository
(`skein/`), a clone of skein-sdk on branch `rt-b` (`skein-sdk/`) and the app (`names/`).

1. Build the host:

   ```
   (cd skein/gohost && go build -o ../skein ./cmd/skein)
   skein/skein version
   ```

2. Make the app. Put the worked app's four files from APPS.md in `names/` (`src/main.zig`,
   `etc/app.json`, `build.zig`, `build.zig.zon`, the last naming the SDK as `../skein-sdk`), then build
   its app folder:

   ```
   (cd names && zig build bin && zig build dist)
   ```

3. Make its image, `names/image/`:

   ```
   mkdir -p names/image/etc
   cp skein/images/default/etc/routes.json names/image/etc/
   echo '{}' > names/image/etc/config.json
   echo '{"install": ["../zig-out/dist/names"]}' > names/image/etc/apps.json
   ```

4. Run the host on a scratch home, with the image known as `names`:

   ```
   skein/skein run -home /tmp/skein-demo -network regtest -listen 127.0.0.1:18080 -image names=names/image
   ```

   The first start makes `/tmp/skein-demo/master.key` (every instance's key is derived from it) and the
   instances `host` and `chain`, both unclaimed.

5. Claim the host instance and create an instance. Both are BRC-104 signed requests to the host
   instance at its own host name, `host.localhost`. This Go program does both with a fresh random key
   (the key lives only in the process, so the instances it is root of can only be used for this demo):

   ```go
   // hostclient: claims a fresh skein host's host instance with a new random key and asks it to
   // create one instance. The key lives only in this process: the instance's root is gone with it.
   //
   //	go run . <host address> <handle> <image name>
   package main

   import (
   	"context"
   	"fmt"
   	"io"
   	"net"
   	"net/http"
   	"os"

   	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
   	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
   	"github.com/bsv-blockchain/go-sdk/wallet"
   )

   func main() {
   	if len(os.Args) != 4 {
   		fmt.Fprintln(os.Stderr, "usage: hostclient <host address> <handle> <image name>")
   		os.Exit(2)
   	}
   	addr, handle, image := os.Args[1], os.Args[2], os.Args[3]
   	key, _ := ec.NewPrivateKey()
   	w, _ := wallet.NewCompletedProtoWallet(key)
   	// BRC-104 shakes hands at the origin's /.well-known/auth, so the host instance is named by its
   	// host name, host.localhost, and every connection goes to the host's address.
   	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
   		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
   	}}
   	af := authhttp.New(w, authhttp.WithHttpClientTransport(tr), authhttp.WithoutLogging())
   	post := func(path, ctype string, body []byte) {
   		resp, err := af.Fetch(context.Background(), "http://host.localhost"+path,
   			&authhttp.SimplifiedFetchRequestOptions{Method: "POST", Headers: map[string]string{"content-type": ctype}, Body: body})
   		if err != nil {
   			fmt.Fprintln(os.Stderr, path+":", err)
   			os.Exit(1)
   		}
   		b, _ := io.ReadAll(resp.Body)
   		resp.Body.Close()
   		if len(b) > 0 && b[0] != '{' {
   			b = nil // the claim answers in dag-cbor; the others in JSON
   		}
   		fmt.Printf("%s %d %s\n", path, resp.StatusCode, b)
   	}
   	post("/kernel/claim", "application/octet-stream", []byte{0xa0}) // dag-cbor {}
   	post("/host/create", "application/json", []byte(fmt.Sprintf(`{"handle":%q,"image":%q}`, handle, image)))
   }
   ```
   <!-- the scratch hostclient, built against go-sdk v1.7.10 (gohost/go.mod) and run against skein
   a2d2cae; the same calls as gohost/cmd/skein/skein_test.go:348-384 -->

   In a folder of its own, with `go.mod`:

   ```
   module hostclient

   go 1.27.0

   require github.com/bsv-blockchain/go-sdk v1.7.10
   ```

   ```
   go mod tidy && go run . 127.0.0.1:18080 demo names
   /kernel/claim 200
   /host/create 200 {"handle":"demo","state":"running"}
   ```

6. Call the app:

   ```
   $ curl -s http://127.0.0.1:18080/@demo/.well-known/skein
   {"handle":"demo","identity":"03…","origin":"http://demo.localhost:18080"}
   $ curl -s -X POST -d '{"name":"alice"}' http://127.0.0.1:18080/@demo/names/claim
   {"name":"alice","at":1797048964024}
   $ curl -s -X POST -d '{"name":"alice"}' http://127.0.0.1:18080/@demo/names/claim
   {"name":"alice","at":1797048964024}
   $ curl -s -X POST -d '{"name": "alice"}' http://127.0.0.1:18080/@demo/names/claim
   {"status":"error","code":"ERR_TAKEN","description":"the name is taken"}
   $ curl -s http://127.0.0.1:18080/@demo/names/name/alice
   {"at":1797048964024,"name":"alice"}
   ```

   The second request is identical to the first, so it is the same thread and gets the same answer.
   The third differs by one space: it is a new request, and its check refuses it. Running the client
   again answers `404` for the claim (the claim row is gone) and `403` for the create (a new key is not
   root). Stop the host with Ctrl-C and delete the scratch home.
<!-- run on a scratch home under skein a2d2cae and again under 0da076f (rt-b f1f4e3e plus these docs):
the answers above are the ones it gave (the identity shortened) -->

## Build and test

Tools: `mise install` (Zig 0.16.0, Go 1.27.2, from `mise.toml`).

- **The host.** `cd gohost && go vet ./... && go test -count=1 ./...`. The binary carries committed
  copies of the kernel and the other wasm modules (`gohost/kernelwasm`, `chainwasm`, `signerwasm`,
  `fuelwasm`, `authwasm`); building it needs only Go. Some tests boot real apps and are skipped unless
  set up: `SKEIN_SIGNER_DIR` (a skein-signer clone on `rt-b`, built), `SKEIN_ONBOARD_DIR` (a
  skein-onboard clone on `rt-b`, with `zig build dist` done), and `SKEIN_NODE_MODULES` (this
  repository's `node_modules`, after `npm install` here: `package.json` exists only for those tests).
- **The kernel.** `scripts/wasmtime-c-api.sh` once (the tests' engine), then
  `cd kernel-zig && zig build test --summary all`. `kernel-zig/build.zig.zon` names skein-sdk by the
  path `../../wt-skein-sdk-next`: a skein-sdk clone on `rt-b`, beside this clone, under that name. Or
  run any build through `scripts/sdk-local.sh` with `SKEIN_SDK_DIR` naming your clone. A change to the
  kernel refreshes its committed copy with `gohost/kernelwasm/update.sh`; the copy's test fails when
  they differ. See [kernel-zig/README.md](kernel-zig/README.md#build).

## Layout

- `kernel-zig/`: the kernel, Zig, built for wasm32; its tests run natively over wasmtime.
- `gohost/`: skein's host, Go. `cmd/skein` is the binary; HOST.md part 2 sorts the packages.
- `images/default/`: the default image: root's kernel operations, the claim row and the BRC-104
  handshake row, no apps.
- `docs/`: these docs.
- `scripts/`: `wasmtime-c-api.sh`, `sdk-local.sh`.
- `programs/test/`, `extras/`: programs and runners kept from the released line; not built here.

## Related repositories

All on branch `rt-b` for this design:

- [skein-sdk](https://github.com/shruggr/skein-sdk): the Zig SDK apps and the kernel build against.
- [skein-signer](https://github.com/shruggr/skein-signer): the signer app, the one app that starts
  signing threads.
- [skein-onboard](https://github.com/shruggr/skein-onboard): the onboarding app (BRC-169 handles and
  certificates), a full app using checks, waits and the signer.
