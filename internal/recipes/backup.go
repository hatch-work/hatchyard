package recipes

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Backup is how an app's data is copied consistently (section 2 of
// docs/specs/2026-12-05-hatchyard-backups.md). Exactly one of Hook and
// Files. A recipe with volumes and no backup field gets a file copy of
// every volume.
type Backup struct {
	Hook  *BackupHook `yaml:"hook"`
	Files []string    `yaml:"files"`
}

// BackupHook is a pair of commands run with Kubernetes exec inside the
// app's own container: Command writes a consistent dump to stdout, Restore
// reads that dump from stdin. Name is the dump's file name in a snapshot.
// They are argument lists from the reviewed recipe; nothing a person types
// is ever put into them.
type BackupHook struct {
	Command []string `yaml:"command"`
	Restore []string `yaml:"restore"`
	Name    string   `yaml:"name"`
}

// BackupNameRe is a hook's dump file name.
var BackupNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// HasData reports whether the app keeps anything worth backing up: a
// volume.
func (r *Recipe) HasData() bool { return len(r.Run.Volumes) > 0 }

// BackupFiles is the paths a file copy reads: backup.files, or every
// volume's path. Empty for a hook or an app without volumes.
func (r *Recipe) BackupFiles() []string {
	if r.Backup != nil && r.Backup.Hook != nil {
		return nil
	}
	if r.Backup != nil && len(r.Backup.Files) > 0 {
		return r.Backup.Files
	}
	var out []string
	for _, v := range r.Run.Volumes {
		out = append(out, v.Path)
	}
	return out
}

// VolumeFor is the volume a path inside the container is on, and the
// path relative to the volume's root ("" for the root itself).
func (r *Recipe) VolumeFor(p string) (Volume, string, bool) {
	for _, v := range r.Run.Volumes {
		if p == v.Path {
			return v, "", true
		}
		if rest, ok := strings.CutPrefix(p, v.Path+"/"); ok {
			return v, rest, true
		}
	}
	return Volume{}, "", false
}

func (p *parser) checkBackup(r *Recipe) {
	b := r.Backup
	if b == nil {
		return
	}
	if !r.HasData() {
		p.at(RuleBackup, "backup is only for an app with a volume; this app keeps nothing to back up", "backup")
		return
	}
	switch {
	case b.Hook != nil && len(b.Files) > 0:
		p.at(RuleBackup, "backup takes one of hook or files, not both", "backup")
		return
	case b.Hook == nil && len(b.Files) == 0:
		p.at(RuleBackup, "backup needs a hook or files", "backup")
		return
	}
	if h := b.Hook; h != nil {
		if len(h.Command) == 0 {
			p.at(RuleBackup, "backup.hook.command must name the command that writes the dump to stdout", "backup", "hook", "command")
		}
		if len(h.Restore) == 0 {
			p.at(RuleBackup, "backup.hook.restore must name the command that reads the dump from stdin", "backup", "hook", "restore")
		}
		for _, list := range []struct {
			key  string
			args []string
		}{{"command", h.Command}, {"restore", h.Restore}} {
			for i, a := range list.args {
				if strings.Contains(a, "${") {
					p.at(RuleBackup, "backup commands take no ${...} references; read the app's own environment variables instead", "backup", "hook", list.key, strconv.Itoa(i))
				}
			}
		}
		if !BackupNameRe.MatchString(h.Name) {
			p.at(RuleBackup, fmt.Sprintf("backup.hook.name %q must be a file name: lower-case letters, digits, '.', '_' and '-'", h.Name), "backup", "hook", "name")
		}
		return
	}
	seen := map[string]bool{}
	for i, f := range b.Files {
		loc := []string{"backup", "files", strconv.Itoa(i)}
		if !strings.HasPrefix(f, "/") || path.Clean(f) != f {
			p.at(RuleBackup, fmt.Sprintf("backup path %q must be an absolute, clean path", f), loc...)
			continue
		}
		if _, _, ok := r.VolumeFor(f); !ok {
			p.at(RuleBackup, fmt.Sprintf("backup path %q is not on any of the app's volumes", f), loc...)
		}
		if seen[f] {
			p.at(RuleDuplicate, fmt.Sprintf("backup path %q is listed more than once", f), loc...)
		}
		seen[f] = true
	}
}
