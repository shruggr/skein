// Package hostimage is the stock host's host-instance image (design section 8: the host instance is
// booted as the genesis of a home), embedded in the binary: image/ (the kernel's rows with the claim
// row, so the host instance is born unclaimed and whoever claims it is root; no config; etc/apps.json
// installs ../app) and the app tree app/ (etc/app.json, bin/host.wasm: the host app, its source in
// app/src, `zig build bin` in app/ writes the module; hostimage_test.go checks a fresh build against
// it). A host given another image folder (host.Config.HostImage, a product's) boots that instead.
package hostimage

import (
	"embed"

	"github.com/shruggr/skein/gohost/boot"
)

//go:embed image app/etc/app.json app/bin/host.wasm
var files embed.FS

// Image: the embedded image, as the boot takes one.
func Image() boot.Image { return boot.Image{FS: files, Root: "image"} }
