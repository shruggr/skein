// Package chainimage is the stock host's chain-instance image (plan-chain-instance.md section 11),
// embedded in the binary: image/ holds the kernel's rows with the claim row, so the chain instance is
// born unclaimed and whoever claims it is root, as the host instance; and the rejection row, POST
// /kernel/reject, role chain.status, handler kernel.reject (the kernel honours it only in the instance
// whose handle is `chain`). No apps, no config. The host makes the instance at a home's first start
// (host/chaininst.go), granting chain.status to the broadcaster's key; a user making it by hand from
// this image gets the same instance, and root grants the role with `grant`.
package chainimage

import (
	"embed"

	"github.com/shruggr/skein/gohost/boot"
)

//go:embed image
var files embed.FS

// Image: the embedded image, as the boot takes one.
func Image() boot.Image { return boot.Image{FS: files, Root: "image"} }
