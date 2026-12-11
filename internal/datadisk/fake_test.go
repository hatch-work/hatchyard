package datadisk

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
)

// fakeHost is a machine in memory: files, folders, links, mounts and the
// programs' answers. Mounting and unmounting change its mountinfo.
type fakeHost struct {
	files map[string][]byte
	dirs  map[string]bool
	links map[string]string
	// mounts are mountinfo lines: dev root point fstype source.
	mounts []mountEntry
	trees  map[string]TreeCount
	usage  map[string][2]uint64
	// answer gives a program's output; nil output and nil error is "".
	answer func(cmd string) ([]byte, error)
	ran    []string
	// failOn makes the command that starts with it fail.
	failOn string
	// k3sStopped: systemctl stop k3s ran, and no start after it.
	k3sStopped bool
}

func newFakeHost() *fakeHost {
	h := &fakeHost{
		files: map[string][]byte{"/etc/fstab": []byte("UUID=root-uuid / ext4 defaults 0 1\n")},
		dirs:  map[string]bool{"/": true, "/etc": true},
		links: map[string]string{},
		trees: map[string]TreeCount{},
		usage: map[string][2]uint64{},
		mounts: []mountEntry{
			{Dev: "252:1", Root: "/", Point: "/", FSType: "ext4", Source: "/dev/vda1"},
		},
	}
	return h
}

func (h *fakeHost) mountinfo() []byte {
	var b strings.Builder
	for i, m := range h.mounts {
		fmt.Fprintf(&b, "%d 1 %s %s %s rw,relatime shared:1 - %s %s rw\n", 20+i, m.Dev, m.Root, m.Point, m.FSType, m.Source)
	}
	return []byte(b.String())
}

func (h *fakeHost) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.TrimSpace(name + " " + strings.Join(args, " "))
	h.ran = append(h.ran, cmd)
	if h.failOn != "" && strings.HasPrefix(cmd, h.failOn) {
		return nil, &CmdError{Name: name, Code: 1, Output: "failed on purpose"}
	}
	switch {
	case cmd == "systemctl stop k3s":
		h.k3sStopped = true
	case cmd == "systemctl start k3s":
		h.k3sStopped = false
	case cmd == "systemctl is-active --quiet k3s" && h.k3sStopped:
		return nil, &CmdError{Name: name, Code: 3}
	case name == "mount" && len(args) == 3 && args[0] == "--bind":
		var src mountEntry
		for _, m := range h.mounts {
			if strings.HasPrefix(args[1], m.Point+"/") && m.Point != "/" {
				src = m
			}
		}
		h.mounts = append(h.mounts, mountEntry{Dev: src.Dev, Root: strings.TrimPrefix(args[1], src.Point), Point: args[2], FSType: src.FSType, Source: src.Source})
	case name == "mount":
		h.mounts = append(h.mounts, mountEntry{Dev: "8:16", Root: "/", Point: args[len(args)-1], FSType: "ext4", Source: args[len(args)-2]})
	case name == "umount":
		for i := len(h.mounts) - 1; i >= 0; i-- {
			if h.mounts[i].Point == args[0] {
				h.mounts = append(h.mounts[:i], h.mounts[i+1:]...)
				break
			}
		}
	}
	if h.answer != nil {
		return h.answer(cmd)
	}
	return nil, nil
}

func (h *fakeHost) ReadFile(name string) ([]byte, error) {
	if name == mountinfoPath {
		return h.mountinfo(), nil
	}
	b, ok := h.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return b, nil
}

func (h *fakeHost) WriteFile(name string, data []byte, _ fs.FileMode) error {
	if !h.dirs[parentDir(name)] {
		return fmt.Errorf("no folder %s", parentDir(name))
	}
	h.files[name] = append([]byte(nil), data...)
	return nil
}

func (h *fakeHost) MkdirAll(name string, _ fs.FileMode) error {
	for p := name; p != "/" && p != ""; p = parentDir(p) {
		h.dirs[p] = true
	}
	return nil
}

func (h *fakeHost) Rename(oldpath, newpath string) error {
	if !h.Exists(oldpath) {
		return fs.ErrNotExist
	}
	move := func(k string) (string, bool) {
		if k == oldpath {
			return newpath, true
		}
		if strings.HasPrefix(k, oldpath+"/") {
			return newpath + strings.TrimPrefix(k, oldpath), true
		}
		return "", false
	}
	for k, v := range h.files {
		if n, ok := move(k); ok {
			delete(h.files, k)
			h.files[n] = v
		}
	}
	for k := range h.dirs {
		if n, ok := move(k); ok {
			delete(h.dirs, k)
			h.dirs[n] = true
		}
	}
	return nil
}

func (h *fakeHost) Remove(name string) error {
	if _, ok := h.files[name]; ok {
		delete(h.files, name)
		return nil
	}
	if !h.dirs[name] {
		return fs.ErrNotExist
	}
	if names, _ := h.Entries(name); len(names) > 0 {
		return fmt.Errorf("%s is not empty", name)
	}
	delete(h.dirs, name)
	return nil
}

func (h *fakeHost) Exists(name string) bool {
	_, f := h.files[name]
	return f || h.dirs[name]
}

// Entries lists a folder; a folder with a mount on it lists what the
// mounted file system holds, which the fake keeps under the disk's folder.
func (h *fakeHost) Entries(dir string) ([]string, error) {
	seen := map[string]bool{}
	add := func(k string) {
		if strings.HasPrefix(k, dir+"/") {
			rest := strings.TrimPrefix(k, dir+"/")
			seen[strings.SplitN(rest, "/", 2)[0]] = true
		}
	}
	for k := range h.files {
		add(k)
	}
	for k := range h.dirs {
		add(k)
	}
	var out []string
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

func (h *fakeHost) EvalSymlinks(name string) (string, error) {
	if t, ok := h.links[name]; ok {
		return t, nil
	}
	if strings.HasPrefix(name, "/dev/") && !strings.HasPrefix(name, "/dev/disk/") {
		return name, nil
	}
	return "", os.ErrNotExist
}

func (h *fakeHost) Usage(name string) (uint64, uint64, error) {
	u, ok := h.usage[name]
	if !ok {
		return 0, 0, fs.ErrNotExist
	}
	return u[0], u[1], nil
}

func (h *fakeHost) Tree(dir string) (TreeCount, error) { return h.trees[dir], nil }

// ranAll is the commands run, one a line.
func (h *fakeHost) ranAll() string { return strings.Join(h.ran, "\n") }
