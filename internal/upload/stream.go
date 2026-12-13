package upload

// An upload sent in parts (the gateway's upload sessions): each part's
// files are checked at once, as FromFiles checks them, and the caps count
// across every part. The kept files' bytes are handed to a keep function
// as they come, so the stream holds only their paths and sizes.

import (
	"errors"
	"fmt"
	"maps"
	"sort"
)

// Stream checks an upload that comes in parts.
type Stream struct {
	b *builder
}

// NewStream begins an upload sent in parts.
func NewStream() *Stream { return &Stream{b: newBuilder()} }

// Add checks the files of one part, as FromFiles does, with the caps and
// the duplicate check counted across every part so far, and calls keep
// with each kept file's path and bytes. A part refused, or whose keep
// fails, changes nothing: the stream is as it was before it.
func (s *Stream) Add(files []File, keep func(path string, data []byte) error) error {
	if len(files) == 0 {
		return errors.New("files is empty: give at least one file")
	}
	saved := s.b.clone()
	err := s.add(files, keep)
	if err != nil {
		s.b = saved
	}
	return err
}

func (s *Stream) add(files []File, keep func(path string, data []byte) error) error {
	for _, f := range files {
		ignored, err := s.b.begin(f.Path)
		if err != nil {
			return err
		}
		if ignored {
			continue
		}
		data, err := decode(f)
		if err != nil {
			return err
		}
		before := len(s.b.files)
		if err := s.b.add(f.Path, data); err != nil {
			return err
		}
		if len(s.b.files) > before {
			if err := keep(f.Path, data); err != nil {
				return fmt.Errorf("%s could not be kept on the server: %w", Show(f.Path), err)
			}
			// Only the path and size stay here; keep holds the bytes.
			s.b.files[before].Data = nil
			s.b.sizes[f.Path] = len(data)
		}
	}
	return nil
}

// Files is how many files the stream keeps so far; Bytes what they hold.
func (s *Stream) Files() int { return len(s.b.files) }

// Bytes is what the kept files hold together.
func (s *Stream) Bytes() int { return s.b.total }

// Skipped is what was left out so far, in path order; never nil.
func (s *Stream) Skipped() []Skipped {
	out := append([]Skipped{}, s.b.skipped...)
	sortSkipped(out)
	return out
}

// Finish is the stream's checked set, each kept file's bytes read back
// with load, which must answer what keep was given.
func (s *Stream) Finish(load func(path string) ([]byte, error)) (*Set, error) {
	b := s.b.clone()
	set, err := b.finish(false)
	if err != nil {
		return nil, err
	}
	for i := range set.Files {
		p := set.Files[i].Path
		data, err := load(p)
		if err != nil {
			return nil, fmt.Errorf("%s could not be read back on the server: %w", Show(p), err)
		}
		if len(data) != s.b.sizes[p] {
			return nil, fmt.Errorf("%s changed on the server while it was kept; begin the upload again", Show(p))
		}
		set.Files[i].Data = data
	}
	return set, nil
}

// sortSkipped sorts skipped by path.
func sortSkipped(skipped []Skipped) {
	sort.Slice(skipped, func(i, j int) bool { return skipped[i].Path < skipped[j].Path })
}

// clone is a copy of b that later adds to either do not change the other.
func (b *builder) clone() *builder {
	c := *b
	c.files = append([]Entry(nil), b.files...)
	c.skipped = append([]Skipped(nil), b.skipped...)
	c.envKeys = maps.Clone(b.envKeys)
	c.lower = maps.Clone(b.lower)
	c.ignored = maps.Clone(b.ignored)
	c.sizes = maps.Clone(b.sizes)
	return &c
}
