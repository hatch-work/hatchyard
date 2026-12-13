package templates

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// MaxStarterBytes caps the starter code pushed to a new repository in one
// commit.
const MaxStarterBytes = 4 << 20

// StarterFile is one file of an install's first commit.
type StarterFile struct {
	Path string
	Data []byte
}

// StarterFiles are the files of an install's first commit: the template's
// starter folder in fsys (the templates built into hatchyard,
// <template>/<starter>/...) plus the files Hatchyard writes (rs.Files,
// deploy/ and the pipeline), which win over a starter file of the same
// path, in path order. The console and the gateway push the same files.
func StarterFiles(fsys fs.FS, template string, rs *RepoStep) ([]StarterFile, error) {
	if rs == nil || rs.Starter == "" {
		return nil, errors.New("the template's starter code comes from another Git repository, which cannot be copied yet")
	}
	if rs.Import != "" {
		return nil, errors.New("this install copies the team's own repository, so it gets no starter code; this is a bug in hatchyard")
	}
	byPath := map[string][]byte{}
	root := path.Join(template, rs.Starter)
	err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		byPath[strings.TrimPrefix(p, root+"/")] = data
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("the template's starter code could not be read: %v", err)
	}
	for p, c := range rs.Files {
		byPath[p] = []byte(c)
	}
	total := 0
	out := make([]StarterFile, 0, len(byPath))
	for p, d := range byPath {
		total += len(d)
		out = append(out, StarterFile{Path: p, Data: d})
	}
	if total > MaxStarterBytes {
		return nil, errors.New("the starter code is larger than can be pushed in one go")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
