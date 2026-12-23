//go:build !embed_web

package web

import "io/fs"

func DefaultFS() fs.FS {
	return nil
}
