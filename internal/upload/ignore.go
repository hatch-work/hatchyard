// Package upload holds the rules of an upload of a site's files that the
// gateway and the console share.
package upload

import "strings"

// IgnoredNames are the folders and files an upload leaves out as not
// needed to run a site, wherever they are in the project. They do not
// count against the caps.
var IgnoredNames = []string{".git", "node_modules", "__MACOSX", ".DS_Store"}

// Ignored says path (forward slashes) is left out: one of its segments is
// one of IgnoredNames.
func Ignored(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		for _, n := range IgnoredNames {
			if seg == n {
				return true
			}
		}
	}
	return false
}
