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

// Paths is where the files a record keeps are on a machine. The host
// paths are the machine's own (/var/lib/rancher/k3s/server); Root, when
// set, is put in front of each of them for the real files, so tests work
// in a folder of their own.
type Paths struct {
	Root string
	// ConfigDir is Hatchyard's config folder, as it is (Root does not
	// apply to it).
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
	read := func(name string, host bool) (Entry, bool, error) {
		file := name
		if host {
			file = p.real(name)
		}
		fi, err := os.Lstat(file)
		if errors.Is(err, os.ErrNotExist) {
			return Entry{}, false, nil
		}
		if err != nil {
			return Entry{}, false, err
		}
		if !fi.Mode().IsRegular() {
			return Entry{}, false, nil
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return Entry{}, false, err
		}
		total += len(data)
		if len(data) > maxEntry || total > maxGather {
			return Entry{}, false, fmt.Errorf("%s is too big to keep in the setup record", name)
		}
		return Entry{Name: name, Mode: fi.Mode().Perm(), Data: data}, true, nil
	}
	names, err := os.ReadDir(p.ConfigDir)
	if err != nil {
		return nil, nil, fmt.Errorf("could not read %s: %v", p.ConfigDir, err)
	}
	for _, d := range names {
		if skip != nil && skip(d.Name()) {
			continue
		}
		e, ok, err := read(filepath.Join(p.ConfigDir, d.Name()), false)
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
		e, ok, err := read(name, true)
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

// NodeNameFile is the k3s settings file a restore writes when the new
// machine's hostname is not the node's name.
func (p Paths) NodeNameFile() string {
	return path.Join(p.configDropIns(), "50-hatchyard-node-name.yaml")
}

// PutNodeName makes k3s keep the node name name on this machine.
func (p Paths) PutNodeName(name string) error {
	return writeFileAtomic(p.real(p.NodeNameFile()), []byte("# Written by hatchyard when this server was restored from its data disk:\n# the node keeps its name, which its volumes are pinned to.\nnode-name: "+name+"\n"), 0o600)
}

// HasDatastore says k3s's datastore is on this machine.
func (p Paths) HasDatastore() bool {
	_, err := os.Stat(p.Datastore())
	return err == nil
}

// ClearDatastoreJournal removes the datastore's write-ahead log and
// shared-memory files, which must not be put next to another datastore.
func (p Paths) ClearDatastoreJournal() error {
	for _, s := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(p.Datastore() + s); err != nil && !errors.Is(err, os.ErrNotExist) {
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
		if err := writeFileAtomic(filepath.Join(p.ConfigDir, e.Name), e.Data, 0o600); err != nil {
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
