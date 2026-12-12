# Images

An image is the folder an instance is made from: its first rows, its settings and the apps it installs.
The kernel makes the instance's first step from it. Making an instance from an image is
[HOST.md](../docs/HOST.md) ("Making instances"); writing one for an app is
[APPS.md](../docs/APPS.md) §14.

- `default/`: root's kernel operations, the claim row and the BRC-104 handshake row (`POST
  /.well-known/auth`, role `anyone`, `kernel.session`); no apps. An app's own image starts from its
  `etc/routes.json`. An image without the handshake row serves no BRC-104 client: its sessions are the
  instance's facts, made only by that row.

## An image's files

```
etc/routes.json    required: the first rows, as the kernel takes them ({kind, path | name, role,
                   checks?, handler, …})
etc/config.json    optional: {defaults?: {<name>: "<text>"}, grants?: {<role>: [<identity key, hex>]}}
etc/apps.json      optional: {install: [<app folder>, …], routes?: [<rows>]}
etc/kernel.wasm    optional: the kernel the instance starts with
```

A `bin/` folder refuses the image: programs come in apps. So do the files `etc/dispatch.json`,
`etc/subscriptions.json` and `etc/reads.json`.
<!-- kernel-zig/src/boot_rules.zig:320-345 -->

`etc/config.json`:

- `defaults`: the instance's settings, each a text value. The kernel reads `fuelPerStep` and
  `callFuelLimit` (APPS.md §11).
- `grants`: roles granted at birth, `{<role>: [<key hex>, …]}`. An image that grants `root` drops its
  claim row: the instance is born with that root.
<!-- kernel-zig/src/boot_manifest.zig:84-131; boot_rules.zig:347-358 -->

`etc/apps.json`:

```json
{
  "install": ["../zig-out/dist/onboard", "../../skein-signer"],
  "routes": [
    { "kind": "request", "path": "/account/register", "role": "user",
      "checks": ["onboard.registrable"], "handler": "onboard.register" }
  ]
}
```
<!-- shape of skein-onboard image/etc/apps.json (rt-b), its signer path as a sibling clone -->

Each `install` entry is one app's folder, relative to the image (`..` and `../<dir>` reach outside it),
installed in order; an entry that is not a folder path (a release tarball `{url, hash}`) is refused.
Each app's manifest is checked, its routes added, and the call names and kernel
services it asks for granted. `routes` are rows of the image's own, added after the apps; they may take
any path and name any installed app's functions.
<!-- kernel-zig/src/boot_rules.zig:360-372, 425-430, 466-481 -->

`etc/kernel.wasm` is installed as the app `kernel` and named by the fact `kernel/code`. When an image
carries none, skein's host adds the kernel it ships.
<!-- gohost/boot/boot.go:318-337 -->
