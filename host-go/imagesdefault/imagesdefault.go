// Package imagesdefault carries the default image (the repo's images/default) inside the executable,
// as kernelwasm carries the kernel: scripts/build.sh copies images/default to imagesdefault/default
// before any build (go:embed cannot reach outside the module; the copy is gitignored), and `all:`
// embeds every file of it, dot-files included. A test pins the embedded tree to the repo's
// images/default (the same git tree id, cbor.TreeHash).
//
// Embedded files carry no execute bit and no symbolic link: an image that needs either is read from a
// directory (images.Load with os.DirFS) instead. images/default has neither.
package imagesdefault

import (
	"embed"
	"io/fs"

	"github.com/shruggr/skein/host-go/images"
)

//go:embed all:default
var embedded embed.FS

// FS is the default image's tree (its root is the image).
func FS() fs.FS {
	sub, err := fs.Sub(embedded, "default")
	if err != nil {
		panic(err) // "default" is a valid path: cannot happen
	}
	return sub
}

// Source is the default image as an images.Source: embedded files, no directory (an etc/apps.json
// entry outside the image is refused), no modules.
func Source() images.Source { return images.Source{FS: FS()} }
