package setuprecord

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Paths is where the files a record keeps are on a machine. Every path is
// the machine's own (/etc/hatchyard); Root, when set, is put in front of
// each one for the real files, so tests work in a folder of their own.
type Paths struct {
	Root string
	// ConfigDir is Hatchyard's config folder.
	ConfigDir string
	// K3sServer is k3s's server folder, which holds its token,
	// certificates, credentials and datastore.
	K3sServer string
	// RancherEtc holds k3s's settings and the node's password.
	RancherEtc string
}

// DefaultPaths are a server's, with Hatchyard's config in configDir.
func DefaultPaths(configDir string) Paths {
	return Paths{ConfigDir: configDir, K3sServer: "/var/lib/rancher/k3s/server", RancherEtc: "/etc/rancher"}
}

// real is p on this machine.
func (p Paths) real(name string) string {
	if p.Root == "" {
		return name
	}
	return filepath.Join(p.Root, filepath.FromSlash(name))
}

// Datastore is k3s's SQLite datastore.
func (p Paths) Datastore() string { return p.real(path.Join(p.K3sServer, "db", "state.db")) }

// DatastoreDir is the folder that holds it.
func (p Paths) DatastoreDir() string { return p.real(path.Join(p.K3sServer, "db")) }

// Etcd says k3s keeps its state in embedded etcd, which a record does not
// hold.
func (p Paths) Etcd() bool {
	_, err := os.Stat(p.real(path.Join(p.K3sServer, "db", "etcd")))
	return err == nil
}

// hostDirs are the folders whose files a record keeps, all of them.
func (p Paths) hostDirs() []string {
	return []string{path.Join(p.K3sServer, "tls"), path.Join(p.K3sServer, "cred"), path.Join(p.K3sServer, "manifests")}
}

// hostFiles are the single files a record keeps when they are there.
func (p Paths) hostFiles() []string {
	return []string{
		path.Join(p.K3sServer, "token"),
		path.Join(p.RancherEtc, "node", "password"),
		path.Join(p.RancherEtc, "k3s", "config.yaml"),
		path.Join(p.RancherEtc, "k3s", "registries.yaml"),
	}
}

// configDropIns is k3s's folder of extra settings files (*.yaml).
func (p Paths) configDropIns() string { return path.Join(p.RancherEtc, "k3s", "config.yaml.d") }

// Allowed says whether a host file may be put back from a record: one of
// the files and folders above, or one of extra (exact paths).
func (p Paths) Allowed(name string, extra []string) bool {
	if checkHostName(name) != nil {
		return false
	}
	for _, f := range append(p.hostFiles(), extra...) {
		if name == f {
			return true
		}
	}
	for _, d := range p.hostDirs() {
		if strings.HasPrefix(name, d+"/") {
			return true
		}
	}
	return path.Dir(name) == p.configDropIns() && strings.HasSuffix(name, ".yaml")
}

// maxGather bounds what Gather reads: k3s's certificates and settings are
// a few hundred KB.
const maxGather = 32 << 20

// Gather reads the files a record keeps: every file of the config folder
// that skip does not leave out, and the host files above with extra
// (exact paths, such as the DNS token file). Missing ones are left out.
func (p Paths) Gather(skip func(name string) bool, extra []string) (config, host []Entry, err error) {
	total := 0
	read := func(name string) (Entry, bool, error) {
		fi, err := os.Lstat(p.real(name))
		if errors.Is(err, os.ErrNotExist) {
			return Entry{}, false, nil
		}
		if err != nil {
			return Entry{}, false, err
		}
		if !fi.Mode().IsRegular() {
			return Entry{}, false, nil
		}
		data, err := os.ReadFile(p.real(name))
		if err != nil {
			return Entry{}, false, err
		}
		total += len(data)
		if len(data) > maxEntry || total > maxGather {
			return Entry{}, false, fmt.Errorf("%s is too big to keep in the setup record", name)
		}
		return Entry{Name: name, Mode: fi.Mode().Perm(), Data: data}, true, nil
	}
	names, err := os.ReadDir(p.real(p.ConfigDir))
	if err != nil {
		return nil, nil, fmt.Errorf("could not read %s: %v", p.ConfigDir, err)
	}
	for _, d := range names {
		if skip != nil && skip(d.Name()) {
			continue
		}
		e, ok, err := read(path.Join(p.ConfigDir, d.Name()))
		if err != nil {
			return nil, nil, err
		}
		if ok {
			e.Name = d.Name()
			config = append(config, e)
		}
	}
	var want []string
	want = append(want, p.hostFiles()...)
	for _, d := range p.hostDirs() {
		err := filepath.WalkDir(p.real(d), func(real string, de fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if de.Type().IsRegular() {
				rel, err := filepath.Rel(p.real(d), real)
				if err != nil {
					return err
				}
				want = append(want, path.Join(d, filepath.ToSlash(rel)))
			}
			return nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("could not read %s: %v", d, err)
		}
	}
	if ins, err := os.ReadDir(p.real(p.configDropIns())); err == nil {
		for _, d := range ins {
			if strings.HasSuffix(d.Name(), ".yaml") {
				want = append(want, path.Join(p.configDropIns(), d.Name()))
			}
		}
	}
	for _, x := range extra {
		if checkHostName(x) == nil {
			want = append(want, x)
		}
	}
	sort.Strings(want)
	for i, name := range want {
		if i > 0 && want[i-1] == name {
			continue
		}
		e, ok, err := read(name)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			host = append(host, e)
		}
	}
	return config, host, nil
}

// PutHost writes the record's host files back where they were, each
// through a temporary file and a rename. A name Allowed refuses is an
// error, and nothing after it is written.
func (p Paths) PutHost(o *Opened, extra []string) error {
	for _, e := range o.Host {
		if !p.Allowed(e.Name, extra) {
			return fmt.Errorf("the setup record holds %s, which Hatchyard does not put back", e.Name)
		}
		if err := writeFileAtomic(p.real(e.Name), e.Data, e.Mode); err != nil {
			return err
		}
	}
	return nil
}

// PutConfig writes config files into the config folder, readable only by
// root, in the order given: the caller puts the install config last, so a
// run cut off before it is not taken for an install.
func (p Paths) PutConfig(entries []Entry) error {
	for _, e := range entries {
		if err := checkConfigName(e.Name); err != nil {
			return err
		}
		if err := writeFileAtomic(p.real(path.Join(p.ConfigDir, e.Name)), e.Data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// writeFileAtomic replaces name with data (mode perm), through a temporary
// file in the same folder.
func writeFileAtomic(name string, data []byte, perm fs.FileMode) error {
	if perm == 0 {
		perm = 0o600
	}
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("could not make %s: %v", dir, err)
	}
	f, err := os.CreateTemp(dir, ".hatchyard-restore-*.tmp")
	if err != nil {
		return fmt.Errorf("could not write %s: %v", name, err)
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(perm); err != nil && !errors.Is(err, os.ErrPermission) {
		f.Close()
		return fmt.Errorf("could not write %s: %v", name, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("could not write %s: %v", name, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("could not write %s: %v", name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("could not write %s: %v", name, err)
	}
	if err := os.Rename(f.Name(), name); err != nil {
		return fmt.Errorf("could not write %s: %v", name, err)
	}
	return nil
}
