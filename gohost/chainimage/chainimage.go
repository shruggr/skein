// Package chainimage is the stock host's chain-instance image (plan-chain-module.md 5.4, Q-I),
// embedded in the binary: image/ (the kernel's rows with the claim row, so the chain instance is born
// unclaimed and whoever claims it is root, as the host instance; no config; etc/apps.json installs
// ../app and names the instance's one row, POST /reject, role feedback.status, check chain.reject,
// handler feedback.reject) and the app tree app/ (etc/app.json: the app `feedback`, services
// ["chain"], the role `status`; bin/feedback.wasm: its one program, the row's handler, its source in
// app/src; `zig build bin` in app/ writes the module; chainimage_test.go checks a fresh build against
// it). The host makes the instance at a home's first start (host/chaininst.go), granting
// feedback.status to the broadcaster's key; a user making it by hand from this image gets the same
// instance, and root grants the role with `grant`.
package chainimage

import (
	"embed"

	"github.com/shruggr/skein/gohost/boot"
)

//go:embed image app/etc/app.json app/bin/feedback.wasm
var files embed.FS

// Image: the embedded image, as the boot takes one.
func Image() boot.Image { return boot.Image{FS: files, Root: "image"} }
