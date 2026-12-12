//go:build !unix

package cli

import "os"

// ownerOf is a file's owner; there is none to read here.
func ownerOf(os.FileInfo) (uid, gid int, ok bool) { return 0, 0, false }
