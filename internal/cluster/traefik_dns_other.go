//go:build !unix

package cluster

import "io/fs"

// fileOwner reports no owner where the system keeps no user ids.
func fileOwner(fs.FileInfo) (int, bool) { return 0, false }
