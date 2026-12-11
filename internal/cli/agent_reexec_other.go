//go:build !unix

package cli

import "errors"

// reexecProgram cannot replace the running process here.
func reexecProgram(path string, args, env []string) error {
	return errors.New("restarting in place needs Linux")
}

// rootOnlyFolder cannot tell who owns a folder here.
func rootOnlyFolder(dir string) error {
	return errors.New("who owns a folder can only be checked on Linux")
}
