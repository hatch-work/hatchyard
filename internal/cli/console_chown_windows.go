//go:build windows

package cli

// chownLikeDB does nothing on Windows, which has no uid or gid.
func chownLikeDB(path, dbPath string) error { return nil }
