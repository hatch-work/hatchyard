package cli

// hatchyard upgrade, run by hand as root, brings an older server to the
// layout an upgrade request needs: the program moves to its own folder,
// /usr/local/lib/hatchyard, with /usr/local/bin/hatchyard a link to it
// (migrateProgramLayout), and the installer agent's systemd unit is
// rewritten to the one this hatchyard writes, for the real program file
// (refreshAgentUnit), so the agent may replace the program there. The
// program and config folder are read from the unit as it is, never
// guessed; a unit that cannot be read that way is left alone.
//
// Neither runs when the agent itself runs the upgrade: its service may
// not write /etc or /usr/local/bin.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// refreshAgentUnit rewrites the agent's unit when it exists and differs
// from what agentUnit writes now for the same program and config folder,
// then reloads systemd. It needs root on Linux, and does nothing
// otherwise. It reports whether the unit was rewritten; the caller then
// restarts the agent so it runs under the new unit. Nothing here fails the
// upgrade: a problem is said in one line with the command to run instead.
func refreshAgentUnit(io IO) bool {
	if agentDeps.goos() != "linux" || agentDeps.euid() != 0 {
		return false
	}
	unitPath := agentDeps.unitPath
	b, err := os.ReadFile(unitPath)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	manual := "sudo hatchyard agent install"
	if err != nil {
		fmt.Fprintf(io.Stdout, "Could not read the installer agent's service settings in %s (%v), so they were left as they are. To bring them up to date, run: %s\n", unitPath, err, manual)
		return false
	}
	old := string(b)
	exe, dir, ok := parseAgentUnit(old)
	if !ok {
		fmt.Fprintf(io.Stdout, "The installer agent's service settings in %s are not in the form hatchyard writes, so they were left as they are. To bring them up to date, run: %s\n", unitPath, manual)
		return false
	}
	// After migrateProgramLayout the unit's program is a link: the unit
	// gets the real file, in the folder the service may write.
	if real, err := filepath.EvalSymlinks(exe); err == nil && path.IsAbs(filepath.ToSlash(real)) {
		exe = filepath.ToSlash(real)
	}
	ensureSSHTrustDir()
	unit := agentUnit(exe, dir)
	if unit == old {
		return false
	}
	// An older unit may hold the error reporting address itself; it moves
	// to the env file, as agent install does, so it is not lost.
	envPath := filepath.Join(dir, agentEnvFile)
	if dsn := currentAgentDSN(envPath, old); dsn != "" {
		if _, err := writeAgentEnv(envPath, dsn); err != nil {
			fmt.Fprintf(io.Stdout, "The installer agent's service settings in %s were left as they are: %s To bring them up to date, run: %s\n", unitPath, sentence(err), manual)
			return false
		}
	}
	if err := writeFile0600(unitPath, []byte(unit)); err != nil {
		fmt.Fprintf(io.Stdout, "Could not update the installer agent's service settings in %s: %s To bring them up to date, run: %s\n", unitPath, sentence(err), manual)
		return false
	}
	if err := os.Chmod(unitPath, 0o644); err != nil {
		fmt.Fprintf(io.Stdout, "Could not make %s readable (%v). Run: %s\n", unitPath, err, manual)
	}
	if err := agentDeps.systemctl("daemon-reload"); err != nil {
		fmt.Fprintf(io.Stdout, "Updated the installer agent's service settings in %s, but systemctl daemon-reload failed: %s Run: sudo systemctl daemon-reload && sudo systemctl restart %s\n", unitPath, sentence(err), agentUnitName)
		return true
	}
	fmt.Fprintf(io.Stdout, "Updated the installer agent's service settings in %s.\n", unitPath)
	return true
}

// parseAgentUnit reads the program and config folder from a unit agentUnit
// wrote: its ExecStart line must be exactly the one agentUnit writes for
// them, and both must be absolute paths.
func parseAgentUnit(unit string) (exe, dir string, ok bool) {
	var line string
	for _, l := range strings.Split(unit, "\n") {
		if rest, found := strings.CutPrefix(strings.TrimRight(l, "\r"), "ExecStart="); found {
			if line != "" {
				return "", "", false
			}
			line = rest
		}
	}
	words, ok := systemdWords(line)
	if !ok || len(words) != 4 || words[1] != "agent" || words[2] != "--config-dir" {
		return "", "", false
	}
	exe, dir = words[0], words[3]
	if !path.IsAbs(exe) || !path.IsAbs(dir) {
		return "", "", false
	}
	if systemdArg(exe)+" agent --config-dir "+systemdArg(dir) != line {
		return "", "", false
	}
	return exe, dir, true
}

// systemdWords splits a unit line written with systemdArg into its words:
// a word is plain, or in double quotes with \" and \\ inside; %% and $$
// are % and $.
func systemdWords(s string) ([]string, bool) {
	var words []string
	undouble := strings.NewReplacer("%%", "%", "$$", "$")
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			return words, true
		}
		var w strings.Builder
		if s[0] == '"' {
			i := 1
			closed := false
			for i < len(s) {
				c := s[i]
				if c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
					w.WriteByte(s[i+1])
					i += 2
					continue
				}
				if c == '"' {
					closed = true
					i++
					break
				}
				w.WriteByte(c)
				i++
			}
			if !closed || (i < len(s) && s[i] != ' ' && s[i] != '\t') {
				return nil, false
			}
			s = s[i:]
		} else {
			end := strings.IndexAny(s, " \t")
			if end < 0 {
				end = len(s)
			}
			if strings.ContainsAny(s[:end], `"'\`) {
				return nil, false
			}
			w.WriteString(s[:end])
			s = s[end:]
		}
		words = append(words, undouble.Replace(w.String()))
	}
}

// migrateProgramLayout moves a hatchyard program at programLayout.legacy,
// the one running now, to programLayout.dir, and puts a link to it in its
// old place. It needs root on Linux, and does nothing otherwise, or when
// the program is already a link or is not the one running. Nothing here
// fails the upgrade.
func migrateProgramLayout(io IO) {
	if agentDeps.goos() != "linux" || agentDeps.euid() != 0 {
		return
	}
	legacy := programLayout.legacy
	fi, err := os.Lstat(legacy)
	if err != nil || !fi.Mode().IsRegular() {
		return
	}
	exe, err := agentDeps.executable()
	if err != nil || filepath.Clean(exe) != filepath.Clean(legacy) {
		return
	}
	target := filepath.Join(programLayout.dir, "hatchyard")
	if err := moveProgram(legacy, target); err != nil {
		fmt.Fprintf(io.Stdout, "Could not move hatchyard to %s (%v); it stays at %s, so the console cannot upgrade this server yet. Run again: sudo hatchyard upgrade\n", target, err, legacy)
		return
	}
	fmt.Fprintf(io.Stdout, "Moved hatchyard to %s; %s now links to it.\n", target, legacy)
}

// moveProgram copies legacy to target (in a folder made for it, root's
// only), then puts a link to target in legacy's place, each in one step.
func moveProgram(legacy, target string) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hatchyard-move-*")
	if err != nil {
		return err
	}
	in, err := os.Open(legacy)
	if err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	_, err = io.Copy(tmp, in)
	in.Close()
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), target)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	link := legacy + ".link"
	os.Remove(link)
	if err := os.Symlink(target, link); err != nil {
		return err
	}
	if err := os.Rename(link, legacy); err != nil {
		os.Remove(link)
		return err
	}
	return nil
}
