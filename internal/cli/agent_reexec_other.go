//go:build !unix

package cli

import "errors"

// reexecProgram cannot replace the running process here.
func reexecProgram(path string, args, env []string) error {
	return errors.New("restarting in place needs Linux")
}
